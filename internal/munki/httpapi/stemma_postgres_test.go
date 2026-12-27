//go:build postgres

package httpapi

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// Run with STEMMA_BIN pointing at a Stemma build with the Woodstar destination.
func TestStemmaPublication(t *testing.T) {
	repo, root, writes, call := stemmaFixture(t)
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resource := func(name, version, refs string) string {
		return fmt.Sprintf(`apiVersion: stemma/v1alpha1
kind: MacSoftware
metadata:
  name: %s
spec:
  destinations:
    school:
      retention: {keep: 1}
      pkginfo:
        installer_type: nopkg
        version: '%s'
        requires: %s
`, name, version, refs)
	}
	check := func(method string, wantPrune, wantPackages int) {
		t.Helper()
		out := call(method, "--json", "--offline")
		var report struct {
			Summary struct {
				Resources int `json:"resources"`
				Removed   int `json:"removed"`
				Changed   int `json:"changed"`
				Failed    int `json:"failed"`
			} `json:"summary"`
		}
		if err := json.Unmarshal(out, &report); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := repo.db.QueryRow(t.Context(), "SELECT count(*) FROM munki_packages").Scan(&count); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: changed=%d removed=%d live=%d", method, report.Summary.Changed, report.Summary.Removed, count)
		if report.Summary.Resources == 0 {
			t.Fatal("no resources selected")
		}
		if count != wantPackages || report.Summary.Removed != wantPrune || report.Summary.Failed != 0 {
			t.Fatalf("%s removed %d, want %d, failed %d, packages %d, want %d", method, report.Summary.Removed, wantPrune, report.Summary.Failed, count, wantPackages)
		}
	}
	write("runtime.software.yaml", resource("z-runtime", "1", "[]"))
	call("validate", "--locked", "--offline")
	check("apply", 0, 1)
	write("runtime.software.yaml", resource("z-runtime", "2", "[]"))
	write("app.software.yaml", resource("a-consumer", "1", "[{resource: {kind: MacSoftware, name: z-runtime}, version: '1'}]"))
	check("plan", 0, 1)
	check("apply", 0, 3)
	check("apply", 0, 3)
	// Reverse the dependency. The consumer now runs first, but a pin it
	// releases must survive until the next plan sees the change.
	write("app.software.yaml", resource("a-consumer", "1", "[]"))
	write("runtime.software.yaml", resource("z-runtime", "2", "[{resource: {kind: MacSoftware, name: a-consumer}}]"))
	check("plan", 0, 3)
	check("apply", 0, 3)
	check("plan", 1, 3)
	check("apply", 1, 2)
	before := writes.Load()
	check("apply", 0, 2)
	if writes.Load() != before {
		t.Fatal("repeated cleanup wrote to the API")
	}
}

func stemmaFixture(t *testing.T) (munkiFixture, string, *atomic.Int64, func(...string) []byte) {
	t.Helper()
	binary := os.Getenv("STEMMA_BIN")
	if binary == "" {
		t.Skip("set STEMMA_BIN to exercise the Stemma CLI")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("STEMMA_BIN must be an absolute executable path")
	}
	repo := newMunkiFixture(t)
	root := t.TempDir()
	var writes atomic.Int64
	const key = "synthetic-integration-key"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "invalid test key", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		repo.router.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	ca := filepath.Join(root, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`apiVersion: stemma/v1alpha1
kind: Project
metadata:
  name: contract
spec:
  imports: ['*.software.yaml']
  destinations:
    school:
      operation: woodstar
      config:
        url: %s
        api_key: "{{ env.WOODSTAR_TEST_KEY }}"
`, server.URL)
	if err := os.WriteFile(filepath.Join(root, "stemma.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) []byte {
		t.Helper()
		before := writes.Load()
		c := exec.CommandContext(t.Context(), binary, append([]string{"--no-progress", "--jobs", "1"}, args...)...) // #nosec G204 G702 -- explicit test executable, arguments owned by this test.
		c.Dir = root
		c.Env = []string{
			"HOME=" + root, "STEMMA_CACHE_DIR=" + filepath.Join(root, "cache"),
			"WOODSTAR_TEST_KEY=" + key, "SSL_CERT_FILE=" + ca, "SSL_CERT_DIR=" + root,
		}
		var out, diagnostics bytes.Buffer
		c.Stdout = &out
		c.Stderr = &diagnostics
		err := c.Run()
		if strings.Contains(out.String()+diagnostics.String(), key) {
			t.Fatal("key printed")
		}
		if err != nil {
			t.Fatalf("%v: %v: %.380s %.200s", args, err, diagnostics.String(), out.String())
		}
		if args[0] != "apply" && writes.Load() != before {
			t.Fatalf("unexpected write %v", args)
		}
		return out.Bytes()
	}
	return repo, root, &writes, call
}
