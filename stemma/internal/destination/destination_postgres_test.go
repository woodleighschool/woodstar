//go:build postgres

package destination

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	destinationapi "github.com/woodleighschool/woodstar/stemma/internal/destination/api"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/woodleighschool/goodies/auth/v2/authn"
	"github.com/woodleighschool/goodies/auth/v2/authz"
	"github.com/woodleighschool/goodies/bloby"
	blobydb "github.com/woodleighschool/goodies/bloby/pgxstore"
	"github.com/woodleighschool/stemma/plugin"

	"github.com/woodleighschool/woodstar/internal/api"
	"github.com/woodleighschool/woodstar/internal/labels"
	labelsapi "github.com/woodleighschool/woodstar/internal/labels/httpapi"
	"github.com/woodleighschool/woodstar/internal/munki"
	"github.com/woodleighschool/woodstar/internal/munki/httpapi"
	"github.com/woodleighschool/woodstar/internal/munki/packages"
	"github.com/woodleighschool/woodstar/internal/munki/software"
	"github.com/woodleighschool/woodstar/internal/testutil/testdb"
)

// repository is the administrative API over PostgreSQL and file storage, as
// the plugin reaches it.
type repository struct {
	connection destinationapi.Config
	objects    *bloby.Service
	software   *software.Store
	packages   *packages.Store
	labels     *labels.Store
	// writes counts the requests that could change the repository or its storage.
	writes *atomic.Int64
	// scan reads the single row a query returns.
	scan func(t *testing.T, sql string, into ...any)
}

func serveRepository(t *testing.T) repository {
	t.Helper()
	db, ctx := testdb.Open(t)
	router := chi.NewRouter()
	var writes atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Storage transfers authorize themselves and never carry the API key.
		if transfer := strings.HasPrefix(r.URL.Path, "/storage/"); transfer == (r.Header.Get("Authorization") == "Bearer synthetic-api-key") {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		router.ServeHTTP(w, r.WithContext(authn.WithPrincipal(r.Context(), &authn.Principal{ID: 1})))
	}))
	t.Cleanup(server.Close)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", caPath)
	t.Setenv("SSL_CERT_DIR", t.TempDir())

	// Upload targets must lead back to this server, so storage starts after it.
	objects, err := bloby.New(ctx, blobydb.New(db), bloby.Config{
		Kind: bloby.KindFile, TransferTTL: time.Minute,
		File: bloby.FileConfig{Root: t.TempDir(), BaseURL: server.URL, CapabilityKeyHex: strings.Repeat("42", 32)},
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	packageStore := packages.NewStore(db, objects)
	softwareStore := software.NewStore(db, objects, packageStore)
	labelStore := labels.NewStore(db)
	cfg := huma.DefaultConfig("test", "test")
	cfg.OpenAPIPath, cfg.DocsPath, cfg.SchemasPath = "", "", ""
	cfg.Components = &huma.Components{Schemas: huma.NewMapRegistry("#/components/schemas/", huma.DefaultSchemaNamer)}
	routes := api.AppRoutes{Protected: humachi.New(router, cfg), Router: router, Transfers: router}
	httpapi.RegisterAPI(routes, httpapi.Dependencies{
		Software: softwareStore, Objects: objects,
		Packages:   munki.NewPackageService(munki.PackageServiceDependencies{Packages: packageStore, DesiredPackagesChanged: func() {}}),
		Authorizer: testAuthorizer{}, Logger: slog.New(slog.DiscardHandler),
	})
	labelsapi.RegisterAPI(routes, labelStore, testAuthorizer{}, slog.New(slog.DiscardHandler))
	router.Handle("/storage/*", objects.TransferHandler())
	return repository{
		connection: destinationapi.Config{URL: server.URL, APIKey: "synthetic-api-key"},
		objects:    objects, software: softwareStore, packages: packageStore, labels: labelStore, writes: &writes,
		scan: func(t *testing.T, sql string, into ...any) {
			t.Helper()
			if err := db.QueryRow(ctx, sql).Scan(into...); err != nil {
				t.Fatal(err)
			}
		},
	}
}

func TestStemmaAdapterPostgresPublishesContent(t *testing.T) {
	repo := serveRepository(t)
	ctx := t.Context()
	request := plugin.ReconcileRequest[destinationapi.Config]{
		Identity: plugin.Identity{Project: "adapter-test", Resource: plugin.ResourceReference{Kind: "MacSoftware", Name: "AdapterInstaller"}, Destination: "woodstar"},
		Config:   repo.connection,
		Artifact: installerFixture(t, "AdapterInstaller.pkg", "synthetic installer bytes; never executed", "1.0"),
		Inputs:   map[string]plugin.Artifact{"icon": iconFixture(t, 10)},
	}
	setPkginfo(t, &request, `{"name":"AdapterInstaller","version":"1.0"}`)
	call := func(method string) plugin.ReconcileResponse {
		t.Helper()
		request.Method = method
		response, err := Handle(ctx, request)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return response
	}
	// published reads an object's bytes back from storage once the repository
	// serves it as the artifact's content.
	published := func(column string, artifact plugin.Artifact) {
		t.Helper()
		var id int64
		repo.scan(t, `SELECT `+column+` FROM munki_packages p JOIN munki_software s ON s.id = p.software_id WHERE s.name = 'AdapterInstaller' AND p.version = '1.0'`, &id)
		object, err := repo.objects.GetByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if object.SHA256Value() != artifact.SHA256 || object.SizeBytesValue() != artifact.Size {
			t.Fatalf("%s is %s (%d bytes), want %s (%d bytes)", column, object.SHA256Value(), object.SizeBytesValue(), artifact.SHA256, artifact.Size)
		}
		stored, err := repo.objects.Open(ctx, *object)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stored.Close() }()
		got, err := io.ReadAll(stored)
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(artifact.Path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s stores other bytes than its artifact", column)
		}
	}
	converged := func() {
		t.Helper()
		before := repo.writes.Load()
		for _, method := range []string{"plan", "apply"} {
			if response := call(method); len(response.Changes) != 0 || repo.writes.Load() != before {
				t.Fatalf("unchanged %s: changes=%+v writes=%d, want %d", method, response.Changes, repo.writes.Load(), before)
			}
		}
	}
	call("apply")
	published("p.installer_object_id", request.Artifact)
	published("s.icon_object_id", request.Inputs["icon"])
	converged()

	// Other bytes at the same version replace the installer where it lives.
	changeInstaller(t, &request, "rebuilt installer bytes")
	call("apply")
	published("p.installer_object_id", request.Artifact)
	published("s.icon_object_id", request.Inputs["icon"])
	converged()
}

func TestStemmaAdapterPostgresReplacesASuiteUnderItsVersion(t *testing.T) {
	repo := serveRepository(t)
	ctx := t.Context()
	var packageID int64
	for _, drawVersion := range []string{"25.1", "25.2"} {
		manifest, draw := suiteApplication("Manifest", "26.2"), suiteApplication("Draw", drawVersion)
		installer := installerFixture(t, "Suite.pkg", "suite with Draw "+drawVersion, "26.2")
		request := plugin.ReconcileRequest[destinationapi.Config]{
			Method: "apply", Prepared: true, Config: repo.connection, Artifact: installer,
			Identity: plugin.Identity{Project: "adapter-test", Resource: plugin.ResourceReference{Kind: "MacSoftware", Name: "Suite"}, Destination: "woodstar"},
			Metadata: raw(map[string]any{"pkginfo": map[string]any{"installs": []any{manifest, draw}}}),
		}
		if _, err := Handle(ctx, request); err != nil {
			t.Fatal(err)
		}
		var titles, versions int
		var foundID int64
		repo.scan(t, `SELECT (SELECT count(*) FROM munki_software), (SELECT count(*) FROM munki_packages)`, &titles, &versions)
		repo.scan(t, `SELECT p.id FROM munki_software s JOIN munki_packages p ON p.software_id = s.id WHERE s.name = 'Suite' AND p.version = '26.2'`, &foundID)
		if titles != 1 || versions != 1 || (packageID != 0 && foundID != packageID) {
			t.Fatalf("suite identity: counts=%d/%d package=%d, previous=%d", titles, versions, foundID, packageID)
		}
		packageID = foundID
		pkg, err := repo.packages.GetByID(ctx, packageID)
		if err != nil {
			t.Fatal(err)
		}
		if len(pkg.Installs) != 2 || pkg.Installs[0].BundleShortVersion != "26.2" || pkg.Installs[1].BundleShortVersion != drawVersion {
			t.Fatalf("suite detection: %+v", pkg.Installs)
		}
		if pkg.InstallerObjectID == nil {
			t.Fatal("suite has no installer")
		}
		object, err := repo.objects.GetByID(ctx, *pkg.InstallerObjectID)
		if err != nil {
			t.Fatal(err)
		}
		if object.SHA256Value() != installer.SHA256 {
			t.Fatalf("installer digest=%s, want %s", object.SHA256Value(), installer.SHA256)
		}
		before := repo.writes.Load()
		for _, method := range []string{"plan", "apply"} {
			request.Method = method
			if response, err := Handle(ctx, request); err != nil || len(response.Changes) != 0 || repo.writes.Load() != before {
				t.Fatalf("unchanged %s: changes=%+v writes=%d, want %d: %v", method, response.Changes, repo.writes.Load(), before, err)
			}
		}
	}
}

func TestStemmaAdapterPostgresLifecycle(t *testing.T) { //nolint:funlen,gocognit,cyclop // Sequential ownership and convergence assertions share one real API lifecycle.
	repo := serveRepository(t)
	ctx := t.Context()
	softwareStore, packageStore, labelStore, writes := repo.software, repo.packages, repo.labels, repo.writes
	dependency, err := softwareStore.Create(ctx, software.CreateMutation{Name: "AdapterDependency"})
	if err != nil {
		t.Fatal(err)
	}
	dependencyPackage, err := packageStore.Create(ctx, packages.PackageCreateMutation{
		SoftwareID: dependency.ID, Version: "2.0", InstallerType: packages.InstallerTypeNoPkg,
	})
	if err != nil {
		t.Fatal(err)
	}
	included, err := labelStore.Create(ctx, labels.LabelMutation{Name: "Adapter included", LabelMembershipType: labels.LabelMembershipTypeManual})
	if err != nil {
		t.Fatal(err)
	}
	excluded, err := labelStore.Create(ctx, labels.LabelMutation{Name: "Adapter excluded", LabelMembershipType: labels.LabelMembershipTypeManual})
	if err != nil {
		t.Fatal(err)
	}
	request := plugin.ReconcileRequest[destinationapi.Config]{
		Identity: plugin.Identity{Project: "adapter-test", Resource: plugin.ResourceReference{Kind: "MacSoftware", Name: "AdapterApp"}, Destination: "woodstar"},
		Config:   repo.connection,
		Metadata: json.RawMessage(fmt.Sprintf(`{"targets":{"include":[{"label_name":%q,"actions":["managed_installs"]}],"exclude":[{"label_name":%q}]}}`, included.Name, excluded.Name)),
		// The peer is found under the Munki name it declares for this destination.
		Peers: map[string]json.RawMessage{"stemma/v1alpha1/MacSoftware/dependency": json.RawMessage(fmt.Sprintf(`{"pkginfo":{"name":%q}}`, dependency.Name))},
	}
	setPkginfo(t, &request, fmt.Sprintf(`{
		"name":"AdapterApp", "version":"1.0", "installer_type":"nopkg",
		"description":"  Managed description  ","category":"Keep category","developer":"Keep publisher",
		"notes":"Keep notes","unattended_install":true,"supported_architectures":["arm64"],
		"force_install_after_date":"2026-10-01T10:00:00.123456789+10:00",
		"preinstall_alert":{"alert_title":"Keep title","alert_detail":"Original detail","ok_label":"Continue"},
		"requires":["%s--%s"],"update_for":[{"resource":{"kind":"MacSoftware","name":"dependency"},"version":"%s"}]
	}`, dependency.Name, dependencyPackage.Version, dependencyPackage.Version))
	request.MinimumOS = &plugin.MinimumOS{Version: "14.0", Origin: "software.minimum_os"}
	call := func(method string) plugin.ReconcileResponse {
		t.Helper()
		request.Method = method
		response, err := Handle(ctx, request)
		if err != nil {
			readback := request
			readback.Method = "plan"
			remaining, planErr := Handle(ctx, readback)
			for _, change := range remaining.Changes {
				t.Logf("remaining %s: before=%s after=%s", change.Field, change.Before, change.After)
			}
			if planErr != nil {
				t.Logf("readback plan: %v", planErr)
			}
			t.Fatalf("%s metadata %s: %v", method, request.Metadata, err)
		}
		return response
	}
	assertCounts := func(titles, versions int) {
		t.Helper()
		var gotTitles, gotVersions int
		repo.scan(t, `SELECT (SELECT count(*) FROM munki_software), (SELECT count(*) FROM munki_packages)`, &gotTitles, &gotVersions)
		if gotTitles != titles || gotVersions != versions {
			t.Fatalf("software/package counts = %d/%d, want %d/%d", gotTitles, gotVersions, titles, versions)
		}
	}
	if response := call("plan"); len(response.Changes) == 0 || writes.Load() != 0 {
		t.Fatalf("initial plan: changes=%+v writes=%d", response.Changes, writes.Load())
	}
	assertCounts(1, 1)
	call("apply")
	// Name and version are the publication's whole identity; no run hands the
	// next one an id.
	type identity struct{ SoftwareID, PackageID int64 }
	published := func() identity {
		t.Helper()
		var found identity
		repo.scan(t, `SELECT s.id, p.id FROM munki_software s JOIN munki_packages p ON p.software_id = s.id WHERE s.name = 'AdapterApp' AND p.version = '1.0'`, &found.SoftwareID, &found.PackageID)
		return found
	}
	created := published()
	read := func() (*software.Software, *packages.Package, software.Targets) {
		t.Helper()
		title, err := softwareStore.GetByID(ctx, created.SoftwareID)
		if err != nil {
			t.Fatal(err)
		}
		pkg, err := packageStore.GetByID(ctx, created.PackageID)
		if err != nil {
			t.Fatal(err)
		}
		targets, err := softwareStore.TargetsForSoftware(ctx, created.SoftwareID)
		if err != nil {
			t.Fatal(err)
		}
		return title, pkg, targets
	}
	assertConverged := func() {
		t.Helper()
		before := writes.Load()
		for _, method := range []string{"plan", "apply"} {
			response := call(method)
			if len(response.Changes) != 0 || writes.Load() != before {
				t.Fatalf("unchanged %s: changes=%+v writes=%d, want %d", method, response.Changes, writes.Load(), before)
			}
		}
		if found := published(); found != created {
			t.Fatalf("identity changed: %+v, want %+v", found, created)
		}
		assertCounts(2, 2)
	}
	title, pkg, targets := read()
	wantDeadline := time.Date(2026, time.October, 1, 0, 0, 0, 123456000, time.UTC)
	if title.Name != "AdapterApp" || title.Description != "Managed description" || pkg.Version != "1.0" || pkg.MinimumOSVersion != "14.0" || pkg.InstallerObjectID != nil || pkg.ForceInstallAfterDate == nil || !pkg.ForceInstallAfterDate.Equal(wantDeadline) {
		t.Fatalf("created defaults and normalization: software=%+v package=%+v", title, pkg)
	}
	wantReferences := []packages.PackageReference{{SoftwareID: dependency.ID, SoftwareName: dependency.Name, PackageID: dependencyPackage.ID, PackageVersion: dependencyPackage.Version}}
	if !reflect.DeepEqual(pkg.Requires, wantReferences) || !reflect.DeepEqual(pkg.UpdateFor, wantReferences) {
		t.Fatalf("native references changed: requires=%+v update_for=%+v", pkg.Requires, pkg.UpdateFor)
	}
	if len(targets.Include) != 1 || targets.Include[0].LabelID != included.ID || targets.Include[0].Package.Strategy != software.PackageLatest || len(targets.Exclude) != 1 || targets.Exclude[0].LabelID != excluded.ID {
		t.Fatalf("created targets = %+v", targets)
	}
	assertConverged()

	// Updating exclusions preserves the omitted include list.
	request.Metadata = json.RawMessage(fmt.Sprintf(`{"targets":{"exclude":[{"label_name":%q}]}}`, excluded.Name))
	setPkginfo(t, &request, `{"name":"AdapterApp","version":"1.0","installer_type":"nopkg","preinstall_alert":{"alert_detail":"Updated detail"}}`)
	before := writes.Load()
	if response := call("plan"); len(response.Changes) == 0 || writes.Load() != before {
		t.Fatalf("update plan: changes=%+v writes=%d, want %d", response.Changes, writes.Load(), before)
	}
	call("apply")
	title, pkg, targets = read()
	if title.Description != "Managed description" || title.Category != "Keep category" || title.Developer != "Keep publisher" || len(targets.Include) != 1 || targets.Include[0].LabelID != included.ID || len(targets.Exclude) != 1 || targets.Exclude[0].LabelID != excluded.ID {
		t.Fatalf("omitted software fields lost: software=%+v targets=%+v", title, targets)
	}
	wantAlert := packages.PackageAlert{Enabled: true, Title: "Keep title", Detail: "Updated detail", OKLabel: "Continue"}
	if pkg.PreinstallAlert != wantAlert || pkg.Notes != "Keep notes" || !pkg.UnattendedInstall || pkg.MinimumOSVersion != "14.0" || pkg.ForceInstallAfterDate == nil || !pkg.ForceInstallAfterDate.Equal(wantDeadline) || !reflect.DeepEqual(pkg.Requires, wantReferences) || !reflect.DeepEqual(pkg.UpdateFor, wantReferences) {
		t.Fatalf("omitted package fields lost: %+v", pkg)
	}
	assertConverged()

	request.Metadata = json.RawMessage(`{"targets":{"include":[],"exclude":[]}}`)
	setPkginfo(t, &request, `{
		"name":"AdapterApp","version":"1.0","installer_type":"nopkg",
		"description":null,"category":"","unattended_install":false,"notes":null,
		"force_install_after_date":null,
		"requires":[],"update_for":[],"supported_architectures":[],"preinstall_alert":null
	}`)
	// Software without a minimum clears the derived field.
	request.MinimumOS = nil
	call("apply")
	title, pkg, targets = read()
	if title.Description != "" || title.Category != "" || title.Developer != "Keep publisher" || len(targets.Include)+len(targets.Exclude) != 0 {
		t.Fatalf("software clearing changed ownership: software=%+v targets=%+v", title, targets)
	}
	wantAlert.Enabled = false
	if pkg.UnattendedInstall || pkg.Notes != "" || pkg.MinimumOSVersion != "" || pkg.ForceInstallAfterDate != nil || len(pkg.Requires)+len(pkg.UpdateFor)+len(pkg.SupportedArchitectures) != 0 || pkg.PreinstallAlert != wantAlert {
		t.Fatalf("package clearing changed ownership: %+v", pkg)
	}
	assertConverged()

	// Retention orders the whole family by the repository's own creation times,
	// including versions that another tool published.
	imported := map[string]*packages.Package{}
	for _, version := range []string{"0.7", "0.8", "0.9"} {
		imported[version], err = packageStore.Create(ctx, packages.PackageCreateMutation{SoftwareID: created.SoftwareID, Version: version, InstallerType: packages.InstallerTypeNoPkg})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Another title requires 0.7, which the package's own scope cannot show.
	holder := dependencyPackage.Mutation()
	holder.Requires = []packages.PackageReferenceMutation{{SoftwareID: created.SoftwareID, PackageID: imported["0.7"].ID}}
	if _, err := packageStore.Update(ctx, dependencyPackage.ID, holder); err != nil {
		t.Fatal(err)
	}
	request.Metadata = json.RawMessage(`{"targets":{},"retention":{"keep":2}}`)
	setPkginfo(t, &request, `{"name":"AdapterApp","version":"1.0","installer_type":"nopkg"}`)
	before = writes.Load()
	if planned := prunedVersions(t, call("plan").Changes); !slices.Equal(planned, []string{"0.8", "0.7"}) || writes.Load() != before {
		t.Fatalf("planned retention=%v writes=%d, want %d", planned, writes.Load(), before)
	}
	// The repository refuses 0.7, which is neither reported nor an error.
	if removed := prunedVersions(t, call("apply").Changes); !slices.Equal(removed, []string{"0.8"}) {
		t.Fatalf("applied retention=%v", removed)
	}
	if removed := prunedVersions(t, call("apply").Changes); len(removed) != 0 {
		t.Fatalf("repeated retention=%v", removed)
	}
	if found := published(); found != created {
		t.Fatalf("identity changed: %+v, want %+v", found, created)
	}
	assertCounts(2, 4)
}

type testAuthorizer struct{}

func (testAuthorizer) CanAll(context.Context, int64, ...authz.Requirement) (bool, error) {
	return true, nil
}
