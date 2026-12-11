# fleeting-plugin-togglebox

GitLab Runner [Fleeting](https://docs.gitlab.com/runner/fleet_scaling/fleeting/) plugin for ToggleBox Cloud VPS. It gives the `docker-autoscaler` and `instance` executors disposable worker VMs, created and destroyed in one ToggleBox service through the User API.

## What you need

- A ToggleBox Cloud VPS service and a personal access token (`tbpat_...`). Create the token at <https://manage.togglebox.com/userapi&action=tokens>. The API reference is at <https://manage.togglebox.com/userapi>.
- A Linux template in that service with an SSH server. For `docker-autoscaler` it also needs Docker installed and running at boot.
- An SSH key pair on the runner manager. The plugin installs the public half on every worker.

## Install

```shell
gitlab-runner fleeting install
```

This reads `plugin = "..."` from `config.toml` and installs the matching release. For a manual install, download `fleeting-plugin-togglebox-linux-amd64` or `-arm64` from the [releases page](https://github.com/toggleboxcloud/fleeting-plugin-togglebox/releases), put it on `PATH` as `fleeting-plugin-togglebox`, make it executable and set `plugin = "fleeting-plugin-togglebox"`.

## Configure

```toml
concurrent = 5

[[runners]]
  name = "togglebox-autoscaler"
  url = "https://gitlab.com"
  token = "glrt-..."
  executor = "docker-autoscaler"

  [runners.docker]
    image = "busybox:latest"

  [runners.autoscaler]
    plugin = "ghcr.io/toggleboxcloud/fleeting-plugin-togglebox:0.1.0-beta.1"
    capacity_per_instance = 1
    max_use_count = 1
    max_instances = 5

    [runners.autoscaler.plugin_config]
      name = "ci"            # the fleet name
      service_id = 1234
      template_id = 288      # your ID for "Dallas - Debian 12", see below
      cpu = 2
      memory = 4             # GB
      network_ids = [0]

    [runners.autoscaler.connector_config]
      username = "root"
      use_static_credentials = true
      key_path = "/etc/gitlab-runner/fleet_ed25519"
      use_external_addr = true
      timeout = "10m"

    [[runners.autoscaler.policy]]
      idle_count = 0
      idle_time = "5m"
```

Set the token in the runner manager's environment as `TOGGLEBOX_API_TOKEN`, so it stays out of `config.toml`.

### `plugin_config`

| Key | Required | Meaning |
|---|---|---|
| `name` | yes | Fleet name: 1-40 lowercase letters, digits or hyphens. Use a different name for every runner manager that shares a service. |
| `service_id` | yes | The ToggleBox service the workers are created in. |
| `template_id` | yes | The template to create workers from, for example the ID of `Dallas - Debian 12`. It also fixes the location. See [Find a template ID](#find-a-template-id). |
| `cpu` | yes | vCPUs per worker. |
| `memory` | yes | Memory per worker, in GB. |
| `disk` | no | Primary disk size in GB. Defaults to the template's size. |
| `network_ids` | usually | Networks to attach, for example `[0]`. Most templates are refused without one. `GET /api/service/<id>/template/<template_id>/limits` lists the IDs the service may use under `quota.network_ids`. |
| `boot_context` | no | Extra context variables for every worker, as a table of `NAME = "value"`. Send a first-boot script base64-encoded as `START_SCRIPT_BASE64`. Up to 32 variables and 32 KiB; values cannot contain `$`. |
| `token` | no | Personal access token. Defaults to `TOGGLEBOX_API_TOKEN`. |
| `url` | no | API origin. Defaults to `https://manage.togglebox.com`. |

### Find a template ID

Template IDs change when ToggleBox publishes a new build, so list them for your service instead of copying one from an example:

```shell
curl -sS -H "Authorization: Bearer $TOGGLEBOX_API_TOKEN" \
  https://manage.togglebox.com/api/service/1234/template-selector \
  | jq -r '.selector.templates[] | "\(.id)\t\(.name)"'
```

Replace `1234` with your service ID. Names look like `Dallas - Debian 12` or `Philadelphia - AlmaLinux 10`.

### `connector_config`

`use_static_credentials = true` and `key_path` are required. The plugin does not generate keys: a generated key would be lost when the runner manager restarts, and the workers still running could no longer be reached. `username` is required too; it is `root` on the ToggleBox Debian 12 template. Only SSH is supported.

Leave `use_external_addr = true` unless the runner manager sits on the same private network as the workers.

## How the fleet is tracked

Every worker is created with `external_ref` set to `fleeting:<name>`. That marker is the only record of ownership, and it is written in the same call that creates the VM.

- The plugin keeps no state file. After a restart it lists the VMs carrying its marker and carries on.
- A worker whose create response was lost still appears in that list and is adopted.
- Destroy sends the marker as `expected_external_ref`, and the API refuses if the VM does not carry it.
- A worker in a failed state is reported to the runner as unhealthy, and the runner deletes it.

Do not edit or remove the external reference on a worker, and do not reuse a fleet `name` for anything else in the same service.

## Boot script

A template without Docker can install it on first boot, at the price of a slower cold start:

```toml
    [runners.autoscaler.plugin_config.boot_context]
      START_SCRIPT_BASE64 = "IyEvYmluL3NoCmN1cmwgLWZzU0wgaHR0cHM6Ly9nZXQuZG9ja2VyLmNvbSB8IHNoCg=="
```

That value is `base64 -w0` of a script that runs `curl -fsSL https://get.docker.com | sh`. The script runs once, as root.

## Suspend and resume

The plugin advertises Fleeting's suspend capability. Suspend is a graceful shutdown and resume is a power-on, so a resumed worker keeps its disk and Docker's image cache. If the guest ignores the graceful request, the API can force it off after the site's grace period. A powered-off worker still holds its disk and addresses, which stay billable.

## Limits

- One location per fleet, because the template decides the location.
- Scale-up waits for each VM to finish creating, so a large burst is as slow as its slowest VM.
- A worker that powers itself off is reported as suspended, not as failed.

## Development

```shell
make test     # go vet and unit tests against a fake API
make build    # dist/linux/{amd64,arm64}/plugin
```

All HTTP goes through [togglebox-go](https://github.com/toggleboxcloud/togglebox-go), pinned in `go.mod`. To build against a local checkout of it, add a `go.work` (ignored by Git): `go work init . ../togglebox-go`.

The integration tests create and destroy real, billable VMs. They are skipped unless these are set:

```shell
export TOGGLEBOX_API_TOKEN=tbpat_...
export TOGGLEBOX_SERVICE_ID=1234
export TOGGLEBOX_TEMPLATE_ID=288   # your ID for "Dallas - Debian 12"
go test -run Integration -v -timeout 40m .
```

## Releasing

A release is an annotated `vX.Y.Z` or `vX.Y.Z-beta.N` tag pushed from `main`:

```shell
git tag -a v0.2.0 -m "v0.2.0" && git push origin v0.2.0
```

CI tests the tag, publishes `dist/` to `ghcr.io` as an OCI artifact with [`fleeting-artifact`](https://gitlab.com/gitlab-org/fleeting/fleeting-artifact) (`make release VERSION=0.2.0`) and creates the GitHub release with both binaries attached. A tag containing `-` becomes a prerelease. `fleeting-artifact` points `latest`, `0` and `0.2` at the highest version, and a beta ranks below its final release, so pin an exact version while only betas exist. Tags are never moved or reused; a bad release is fixed by the next tag. When a release needs a newer togglebox-go, tag that first and bump `go.mod` here.

## License

MIT
