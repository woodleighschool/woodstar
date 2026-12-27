---
sidebar_position: 4.5
title: Stemma
description: Publish software to Woodstar from a Stemma catalog.
---

# Stemma

[Stemma](https://woodleighschool.github.io/stemma/publishing#woodstar) publishes installers, icons and native Munki settings through Woodstar's administrative API.

## Connect

Create an [API key](../configuration/authentication#api-keys) for an account that can edit Munki software and packages. Set `url` to the server's HTTPS origin.

```yaml
spec:
  destinations:
    woodstar:
      operation: woodstar
      config:
        url: https://woodstar.example.com
        api_key: "{{ env.WOODSTAR_API_KEY }}"
```

## Software settings

```yaml
apiVersion: stemma/v1alpha1
kind: MacSoftware
metadata:
  name: example-editor
spec:
  source:
    url: https://downloads.example.com/ExampleEditor.pkg
  destinations:
    woodstar:
      pkginfo:
        display_name: Example Editor
        unattended_install: true
      targets:
        include:
          - label_name: All Hosts
            actions:
              - optional_installs
              - managed_updates
      retention:
        keep: 2
```

`pkginfo` takes native Munki fields, including `RestartAction`, `receipts[].packageid`, `installs[].CFBundleIdentifier`, `items_to_copy`, scripts, alerts and installer environment variables. `name` defaults to the resource name. Stemma derives receipts, installed size, restart action, minimum OS, detection and removal settings from the prepared installer, and `items_to_copy` for an application in a DMG. Fields you set override derived values; a derived value that disappears clears its field.

Updates are sparse. Omitted fields stay unchanged, supplied lists replace their collections, and explicit `false`, `[]` and supported `null` values keep their meaning:

```yaml
pkginfo:
  description: null
  blocking_applications: []
  unattended_install: false
```

## Targets

Write labels by their exact name. Built-in labels such as `All Hosts` can only be included. Unknown labels and invalid exclusions fail before any writes.

```yaml
targets:
  include:
    - label_name: All Hosts
      actions:
        - optional_installs
        - managed_updates
  exclude:
    - label_name: Exam MacBooks
```

Every include follows the software's latest package. See [Targets](munki#targets) for the available actions. Omitted target lists stay unchanged, each supplied `include` or `exclude` list replaces that collection, and setting both to `[]` leaves the software unassigned. New software without targets has no deployment labels.

## Relationships

`requires` and `update_for` entries name software by its Munki name, optionally followed by `--version` for a specific package, and resolve against software already in Woodstar. An entry can instead reference a catalog resource published to the same connection, which links through that resource's Munki name:

```yaml
pkginfo:
  requires:
    - EPSON Drivers
    - resource:
        kind: MacSoftware
        name: rosetta
```

Unknown or ambiguous names fail before anything is written, and `[]` clears the list. Stemma's [publication relationships](https://woodleighschool.github.io/stemma/publishing#publication-relationships) describe how it validates and orders referenced resources.

## Icons

Stemma publishes a resource's [declared icon](https://woodleighschool.github.io/stemma/mac-software#icons) as those exact bytes through the icon API. It creates a missing icon, replaces one whose content changed and keeps published artwork when the resource declares none. Icon changes never create a package version or upload the installer again.

## Items without an installer

A `nopkg` item publishes only scripts and metadata:

```yaml
apiVersion: stemma/v1alpha1
kind: MacSoftware
metadata:
  name: managed-marker
spec:
  destinations:
    woodstar:
      pkginfo:
        version: "1.0"
        installer_type: nopkg
        installcheck_script: |
          #!/bin/sh
          test -f /Library/ManagedMarker && exit 1
          exit 0
        postinstall_script: |
          #!/bin/sh
          touch /Library/ManagedMarker
```

Munki runs the scripts on targeted clients. The version identifies the package, so script or metadata edits at the same version update it in place.

## Identity and retention

Stemma finds a title by exact name and a package by version. It updates matching records in place, including records created outside Stemma. A retry uploads only missing or changed content.

`retention.keep` counts the declared version and the newest other packages by creation time. Targets, `requires` and `update_for` protect pinned packages even when that exceeds the count. A pin released during a run can be pruned on the next run.
