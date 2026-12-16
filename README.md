# hibernator-cost-model

Standalone generator and OCI data-image publisher for **Hibernator Operator** cloud pricing rate cards (`schemaVersion: v1`).

It streams official AWS EC2, RDS, and Spot Advisor bulk pricing feeds, extracts normalized hourly USD rates per region, validates every artifact against the v1 schema and 2 MiB slice budget, and packages the resulting `/rates` directory into a minimal `scratch` OCI image (`ghcr.io/ardikabs/hibernator-cost-model:v1`).

## Schema v1 Contract

The generator outputs the following layout under `--output-dir` (shipped at `/rates` in the OCI image):

```text
/rates/
  manifest.json
  aws/
    eu-west-1.json
    us-east-1.json
    ...
```

The wire types, JSON Schemas (Draft 2020-12), deterministic marshaling, and validators (`ValidateManifest`, `ValidateRateCard`) are imported directly from upstream [`github.com/ardikabs/hibernator/api/costmodel/v1`](https://github.com/ardikabs/hibernator/tree/main/api/costmodel/v1).

### `manifest.json`

```json
{
  "schemaVersion": "v1",
  "version": "2026-12-15",
  "generatedAt": "2026-12-15T12:00:00Z",
  "providers": {
    "aws": {
      "regions": ["eu-west-1", "us-east-1"],
      "sources": [
        {
          "offer": "AmazonEC2",
          "url": "https://pricing.us-east-1.amazonaws.com/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json",
          "version": "20261215000000",
          "publishedAt": "2026-12-15T00:00:00Z"
        }
      ]
    }
  }
}
```

### `<provider>/<region>.json`

Each regional rate card contains rates **only** for its `defaultRegion`, rounded to 4 decimal places, and bounded to `<= 2 MiB` (`2097152` bytes):

```json
{
  "schemaVersion": "v1",
  "provider": "aws",
  "version": "2026-12-15",
  "currency": "USD",
  "defaultRegion": "us-east-1",
  "services": {
    "ec2": {
      "variantDimensions": ["os"],
      "variantDefaults": { "os": "linux" },
      "variants": {
        "os=linux": { "us-east-1": { "m6i.large": 0.096 } }
      },
      "spotDiscountPct": {
        "us-east-1": { "linux": { "m6i.large": 62 } }
      }
    },
    "rds": {
      "variantDimensions": ["engine", "multiAZ"],
      "variantDefaults": { "engine": "mysql", "multiAZ": "false" },
      "variants": {
        "engine=mysql,multiAZ=false": { "us-east-1": { "db.r6g.large": 0.215 } }
      }
    }
  },
  "source": {
    "entries": [ ... ]
  }
}
```

## Image Tags & Releases

Releases run on a weekly schedule (every Sunday at `00:00` UTC) and can also be triggered manually via GitHub Actions (`Release` workflow, `workflow_dispatch`).

Before downloading regional price lists, `cmd/generate` checks upstream `AmazonEC2` and `AmazonRDS` versions (via `region_index.json` for a configurable anchor region) plus the `SpotAdvisor` `Last-Modified` date against the repository's [`LATEST`](LATEST) file:

- If all three match `LATEST` (and `force` is not set), generation and image publishing are skipped.
- If any upstream source changed (or `force` is enabled), the workflow builds fresh rate cards, pushes two multi-arch OCI tags pointing to the same manifest, and commits the updated `LATEST` file (including the effective `AnchorRegion`) to `main` with `chore(release): v1-YYYYMMDD [skip ci]`.
- Anchor region precedence is: `anchor_region` workflow input / `--anchor-region` CLI flag > repository variable `ANCHOR_REGION` > `AnchorRegion` recorded in `LATEST` > `us-east-1`. `AnchorRegion` in `LATEST` is informational reference metadata (changing it does not trigger a rebuild on its own, and any change from the previously recorded anchor region is noted in CLI output and the job summary).

Published OCI tags:

- **`v1-YYYYMMDD`** (e.g. `ghcr.io/ardikabs/hibernator-cost-model:v1-20261215`) — immutable pinned snapshot for deterministic / GitOps deployments.
- **`v1`** (`ghcr.io/ardikabs/hibernator-cost-model:v1`) — floating tag always pointing to the latest `v1` snapshot.

## Kubernetes Usage

### OCI Image Volume (Kubernetes 1.35+ / containerd 2.2+)

Mount `/rates` directly into the Hibernator controller pod using a native OCI `image` volume:

```yaml
spec:
  containers:
    - name: manager
      volumeMounts:
        - name: cost-rates
          mountPath: /etc/hibernator/rates
          subPath: rates
          readOnly: true
  volumes:
    - name: cost-rates
      image:
        reference: ghcr.io/ardikabs/hibernator-cost-model:v1-20261215
        pullPolicy: IfNotPresent
```

### `initContainer` Fallback (Kubernetes < 1.35)

The exact same image ships a static stdlib-only `/copy` binary (`ENTRYPOINT ["/copy"]`, `CMD ["/rates", "/out"]`) that atomically copies `/rates` into an `emptyDir`:

```yaml
spec:
  initContainers:
    - name: cost-rates-init
      image: ghcr.io/ardikabs/hibernator-cost-model:v1-20261215
      args: ["/rates", "/out"]
      volumeMounts:
        - name: cost-rates
          mountPath: /out
  containers:
    - name: manager
      volumeMounts:
        - name: cost-rates
          mountPath: /etc/hibernator/rates
          readOnly: true
  volumes:
    - name: cost-rates
      emptyDir: {}
```

## Local Development & Generation

Run unit tests and `go vet`:

```bash
make vet
make test
```

Generate rate cards locally (for all AWS regions or a specific subset):

```bash
# Specific regions
go run ./cmd/generate --output-dir dist/rates --regions us-east-1,eu-west-1

# All commercial/GovCloud USD regions discovered from AWS region_index.json
make generate

# Skip generation when upstream anchor region (defaults to LATEST AnchorRegion, then us-east-1) and Spot Advisor match LATEST
go run ./cmd/generate --output-dir dist/rates --regions all --latest-file LATEST
# Override anchor region explicitly
go run ./cmd/generate --output-dir dist/rates --regions all --latest-file LATEST --anchor-region us-east-1
```

Build the OCI image locally after generating `dist/rates`:

```bash
make docker-build
```
