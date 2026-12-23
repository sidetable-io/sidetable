# Sidetable CLI

**Your cloud inventory in Excel, refreshed without losing your notes.**

The Sidetable CLI exports your Google Cloud estate (projects, VMs, disks and
buckets) into one Excel workbook, with one sheet per resource type, much like
RVTools does for VMware. It's read-only: it never changes anything in your cloud.

Its main feature is **refreshing a workbook you already maintain**. Teams add
their own columns next to the exported data: owner, description, backup policy,
"can we delete this?". Re-exporting usually wipes those notes. `sidetable
--update` refreshes the cloud columns in place and leaves every other column,
row and sheet alone.

```
sidetable --org 123456789012 --update inventory.xlsx
```

```
  Projects   74 rows: 4 added, 70 updated, 0 deleted
  VMs        85 rows: 1 added, 3 updated, 1 deleted
  Buckets    161 rows: 1 added, 0 updated, 1 deleted
Wrote inventory.xlsx
```

> **Status:** Google Cloud is supported today. AWS and Azure are on the roadmap.
> A hosted version with a shared online table, change history, alerts and
> savings tracking is coming at [sidetable.io](https://sidetable.io).

## What you get

| Sheet | Columns |
|---|---|
| **Summary** | Totals: running VMs, vCPUs, RAM, disk capacity, unattached disks, bucket storage, public buckets, empty buckets, and any warnings |
| **Projects** | ID, name, number, folder path, created, VM/vCPU/RAM/disk/bucket/storage totals per project, one column per label |
| **VMs** | Project, name, zone, status, machine type, vCPUs, memory, OS, internal/external IP, network, disks, provisioning (standard/spot), service account, created, last started, instance ID, labels |
| **Disks** | Project, name, zone/region, type, size, status, in use, attached to, source image, created, last attached/detached, labels |
| **Buckets** | Project, name, location, storage class, size (GiB), object count, public (Yes/No), public access prevention, uniform access, versioning, soft delete, retention, lifecycle rules, autoclass, created, labels |
| **Sync Log** | Every run: what was added, deleted, and which tracked fields changed (status, machine type, external IP, storage class, labels...) with old and new values |

Every sheet gets a **First Seen** date for new rows. Fresh sheets also come
with empty, yellow-headed columns (Owner, Description and so on) for you to
fill in.

## How `--update` works

* Rows are matched by a key: project ID; bucket name; project + zone + name
  for VMs; project + location + name for disks.
* Header spellings are forgiving: `PROJECT_ID`, `Project ID` and `project-id`
  all match, and `Machine_Type` matches `Machine Type`. Your existing headers
  are never renamed.
* Columns Sidetable manages are overwritten with fresh values. **Any other
  column is yours and is never touched.** That includes columns without a
  header and any sheet Sidetable doesn't own.
* Missing columns are added on the right.
* New resources are appended at the bottom and listed in the Sync Log.
* Resources that no longer exist move to a `Deleted <sheet>` sheet with your
  notes and a **Deleted On** date. Use `--on-delete mark` to keep them in place
  and set an `Inventory Status` column instead, or `--on-delete keep`.
* Rows are only treated as deleted if their project was read successfully this
  run. If access to a project fails, its rows stay as they are.
* Rows without a key (notes, manual entries) and duplicate rows are kept.
  Duplicates are reported.
* A backup copy (`name.backup-YYYYMMDD-HHMMSS.xlsx`) is saved before the file
  is overwritten.

## Quick start

1. Download the binary for your OS from [Releases](../../releases), or build it:
   `go install github.com/sidetable-io/sidetable/cmd/sidetable@latest`
2. Sign in: `gcloud auth application-default login`
3. Run it:

```sh
sidetable                                   # every project you can see -> sidetable-inventory-<date>.xlsx
sidetable --org 123456789012                # a whole organization, including sub-folders
sidetable --folder 987654321                # one folder
sidetable --projects proj-a,proj-b          # specific projects
sidetable --query "labels.env:prod"         # projects matching a filter
sidetable --update inventory.xlsx           # refresh an existing workbook
sidetable --only vms,disks --csv ./out      # CSV instead of xlsx, VMs and disks only
```

It also runs as-is in **Cloud Shell**: upload the binary and run it there.

| Flag | Meaning |
|---|---|
| `--org`, `--folder`, `--projects`, `--query` | What to scan (default: every project visible to you) |
| `--only` | Subset of `projects,vms,disks,buckets` |
| `--update FILE` | Refresh an existing workbook (saved in place unless `--out` is given) |
| `--out FILE` | Output path |
| `--csv DIR` | Also write one CSV per sheet (UTF-8 with BOM, so Excel shows Hebrew and other scripts correctly) |
| `--on-delete` | `move` (default), `mark` or `keep` |
| `--concurrency` | Projects scanned in parallel (default 8) |
| `--no-bucket-size` | Skip bucket sizes (read from Cloud Monitoring) |
| `--no-bucket-iam` | Skip the public-access check |
| `--quota-project` | Project to charge API quota to (see Troubleshooting) |

## Security

* **Read-only by design.** The client only sends HTTP GET requests. It cannot
  change anything, whatever permissions your account has.
* It asks for the `cloud-platform.read-only` OAuth scope wherever the
  credential type allows choosing a scope.
* **No keys needed.** It uses your gcloud sign-in (Application Default
  Credentials), the metadata server in Cloud Shell or on GCE, or service
  account impersonation:
  `gcloud auth application-default login --impersonate-service-account=SA_EMAIL`.
  Service account key files work, but aren't recommended.
* It never reads data inside buckets, disks or VMs, only metadata.
* Your data stays on your machine. There is no telemetry.

### Permissions

The easiest option is **Viewer** (`roles/viewer`) on the organization,
folder or project. For least privilege, use the custom role in
[`sidetable-role.yaml`](sidetable-role.yaml):

```
resourcemanager.{organizations,folders,projects}.get/list
compute.instances.list  compute.disks.list  compute.machineTypes.get
storage.buckets.list    storage.buckets.getIamPolicy
monitoring.timeSeries.list
```

Without `storage.buckets.getIamPolicy` the Public column stays empty. Without
`monitoring.timeSeries.list` bucket sizes stay empty. Projects where the
Compute Engine API is not enabled are counted as having no VMs.

## Notes and limitations

* **Bucket sizes** come from Cloud Monitoring (`storage/total_bytes`), which
  Google updates about once a day. New buckets may show 0 for up to a day.
* **OS** is taken from the boot disk license (for example `ubuntu-2204-lts`).
  Custom images may not carry one.
* Memory utilization is not included. It needs the Ops Agent.

## Roadmap

- [ ] AWS: EC2, EBS, S3
- [ ] Azure: VMs, managed disks, storage accounts
- [ ] Google Cloud: Cloud SQL, GKE clusters, snapshots, IP addresses
- [ ] Costs from the billing export

## Troubleshooting

* **"requires a quota project"** (common with user credentials): run
  `gcloud auth application-default set-quota-project PROJECT_ID`, or pass
  `--quota-project PROJECT_ID`.
* **"is it open in Excel?"**: Excel locks open files. Close the workbook and
  run again.
* **A sheet says "matching rows on Project ID + Name only"**: your sheet has no
  Zone column yet. Sidetable adds it on this run and uses the full key from
  then on.

## Building and testing

```sh
go mod tidy          # first time only, creates go.sum
go test ./...        # runs against a built-in fake Google Cloud API, no credentials needed
go build ./cmd/sidetable
```

Releases are built with GoReleaser when a `v*` tag is pushed.

## License

Apache 2.0
