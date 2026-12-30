# Materialize install preflight

Checks that an environment is ready for a self-managed Materialize install,
before you install anything. It covers Kubernetes, the nodes, swap, the metadata
database, object storage, the network, certificates and images. It also checks
that you have every value the install will ask for.

You get a rating for each component and one overall answer: **READY** or
**NOT READY**. Anything that could not be tested is reported as *not checked*,
never as a pass.

> Version 0.1. The speed limits are recommendations, and they have not yet been
> compared with measurements from a range of on-prem sites. You can change every
> one of them in the configuration.

## What you need

- A Kubernetes cluster, and rights to create a cluster role in it
- Helm 3.2 or later (or only Docker, see below)
- The URLs and credentials that Materialize will use for its metadata database
  and object store
- About 40 minutes. The load tests write up to 40 GiB of scratch data to the
  object store and delete it again.

Run it when nothing important depends on the database or object store, because
the load tests will slow other users down.

## Run it with Helm

**1. Build the image and put it in a registry your cluster can reach.**

```bash
docker build --build-arg VERSION=0.1.0 -t registry.example.com/materialize/mz-preflight:0.1.0 .
docker push registry.example.com/materialize/mz-preflight:0.1.0
```

**2. Put the credentials in a Secret,** in the namespace where Materialize will
run (`inputs.instanceNamespace`). Install the checker in that same namespace. The
credentials do not pass through Helm.

```bash
kubectl create namespace materialize-environment
kubectl -n materialize-environment create secret generic mz-preflight \
  --from-file=metadata-database-url \
  --from-file=object-store-url \
  --from-file=license-key \
  --from-file=restore-access-key-id \
  --from-file=restore-secret-access-key \
  --from-file=admin-password \
  --from-file=ca-bundle.pem
```

Each name is a file that holds only that value. Leave out any that do not apply.
To correct one later, delete the Secret and create it again.

| Key | Contents |
|---|---|
| `metadata-database-url` | `postgres://user:password@host:5432/database?sslmode=verify-full` |
| `object-store-url` | `s3://key:secret@bucket/prefix?endpoint=https%3A%2F%2Fhost%3A9000&region=dc1` |
| `license-key` | The key from Materialize. It is checked offline. |
| `restore-access-key-id`, `restore-secret-access-key` | A separate key that can list and delete old object versions |
| `admin-password` | The first administrator's password. Only its presence is checked. |
| `ca-bundle.pem` | Your private CA, if any certificate is signed by one |

In the URLs, encode special characters in passwords and keys: `/` is `%2F`,
`+` is `%2B` and `@` is `%40`.

**3. Describe the install.** Copy [`examples/values.yaml`](examples/values.yaml)
to `my-values.yaml` and fill it in. Set `image` to match the image
from step 1. The rest has two parts:

- `inputs`: the values the install will need, such as the Materialize version
  and the registry
- `answers`: facts a tool cannot measure, such as whether a database failover
  has been tested

**4. Run it.**

```bash
helm install preflight ./chart/mz-preflight \
  --namespace materialize-environment -f my-values.yaml

kubectl -n materialize-environment wait --for=jsonpath='{.status.ready}'=1 job/preflight-1 --timeout=5m
kubectl -n materialize-environment logs -f job/preflight-1
```

**5. Save the report.** There are three versions: `report.html`, `report.json`
and `report.txt`.

```bash
kubectl -n materialize-environment get configmap preflight-report \
  -o jsonpath='{.data.report\.html}' > report.html
```

After you fix something, run it again with
`helm upgrade preflight ./chart/mz-preflight --namespace materialize-environment -f my-values.yaml`.
Each run gets its own job: `preflight-2`, `preflight-3` and so on.

## Run it with Docker

Use this from a machine that has a kubeconfig for the cluster. Put the
credential files from the table above in `./secrets`. The same `my-values.yaml`
works here: only the part under `config:` is used.

```bash
mkdir -p report && chmod 777 report     # the container does not run as root
docker run --rm \
  -v "$PWD/secrets:/secrets:ro" \
  -v "$PWD/my-values.yaml:/config.yaml:ro" \
  -v "$HOME/.kube/config:/kubeconfig:ro" \
  -v "$PWD/report:/report" \
  registry.example.com/materialize/mz-preflight:0.1.0 run \
    --config /config.yaml --secrets-dir /secrets --kubeconfig /kubeconfig \
    --namespace materialize-environment \
    --image registry.example.com/materialize/mz-preflight:0.1.0 \
    --output-dir /report
```

The files in `./secrets` and the kubeconfig must be readable by user 65532, or
add `--user "$(id -u)"`. A kubeconfig that calls a helper program to sign in,
such as a cloud provider's, will not work, because the image contains nothing
else. Use Helm in that case.

The tests still run inside the cluster, in short-lived pods. Without a
kubeconfig, only the database and object store are tested, from the machine you
are on. The rest is reported as not checked, so the answer is NOT READY.

The exit code is 0 for ready, 2 for not ready and 1 if the checker itself
failed.

## Read the result

| Result | Meaning |
|---|---|
| Pass | Meets the requirement |
| Warn | Works, but below what we recommend. Someone at your company and someone at Materialize must both accept it. |
| Fail | Fix it before the install |
| Missing | The install needs this value and you have not supplied it |
| Not checked | Could not be tested, or a question was left blank |

A speed far below what we recommend is a warning too. The top of the report lists
these on their own line, starting "Far slower than recommended". Have the field team at Materialize review them
before you install.

The answer is READY when nothing required has failed, is missing or is not
checked, and every warning has been accepted. Record an accepted warning like
this and run again:

```yaml
config:
  verdict:
    acceptedWarnings:
      - {check: DB-6, customer: "Name", materialize: "Name", note: "larger disk arrives in March"}
```

## Let an AI agent run it

An AI agent can collect the inputs, run the checker and explain the report.
Point it at [`AGENTS.md`](AGENTS.md), which many agents read on their own. If it
only has the image, `docker run --rm IMAGE guide` prints the same text. For
Claude there is also a skill in `.claude/skills/materialize-preflight`, which
loads when you open this repository.

The guide tells the agent never to loosen a limit to get a pass, never to ask
for passwords in chat, and to ask you before it changes the cluster or starts
load tests. An agent can still get things wrong, so create the credentials
yourself. You can also check its work: the top of the report says whether any
setting was changed or any warning accepted, and lists them.

## Change a limit or a rule

Every threshold and policy is configuration, so you never need a new image. To
see them all, with their defaults:

```bash
docker run --rm registry.example.com/materialize/mz-preflight:0.1.0 defaults
```

Include only what you change:

```yaml
config:
  mode: evaluation                       # softer rules for a trial install
  checks:
    DB-1:
      thresholds: {p99PassMs: 30}        # another limit
    SW-7:
      required: false                    # never blocks the answer
    NW-9:
      enabled: false                     # do not run it
    ND-4:
      onFail: {production: warn}         # count a failure as a warning
  run:
    database: {durationSeconds: 60}      # a shorter test
```

Limits on speed are recommendations that we are still confirming on more on-prem
sites, so missing one is a warning by default. To make a result past the "fail"
limit a failure, set `tooSlow` for the checks you want:

```yaml
config:
  checks:
    DB-1: {thresholds: {tooSlow: fail}}    # commit latency
    DB-2: {thresholds: {tooSlow: fail}}    # commit rate
    DB-3: {thresholds: {tooSlow: fail}}    # round trip to the database
    OS-4: {thresholds: {tooSlow: fail}}    # latency of small object store calls
    OS-5: {thresholds: {tooSlow: fail}}    # read throughput
    OS-6: {thresholds: {tooSlow: fail}}    # write throughput
    OS-12: {thresholds: {tooSlow: fail}}   # round trip to the object store
    SW-6: {thresholds: {tooSlow: fail}}    # speed of the swap disk
    NW-3: {thresholds: {tooSlow: fail}}    # bandwidth between nodes
    NW-4: {thresholds: {tooSlow: fail}}    # round trip between nodes
```

`tooSlow` covers speed only. Anything else wrong in these checks still fails, such
as commits that return errors, an object store call that takes over 10 seconds, or
nodes in different sites.

Two safeguards apply. A setting that does not exist is an error, so a typo cannot
silently leave a default in place. And the report lists every limit, rule and
test setting that differs from the defaults. A shortened load test can fail or
warn, but it cannot fully pass.

## Check your file first

```bash
docker run --rm -v "$PWD/my-values.yaml:/c.yaml:ro" \
  registry.example.com/materialize/mz-preflight:0.1.0 check-config /c.yaml
```

This tests nothing. It finds typos, and lists the inputs and answers that are
still blank and the images your cluster must be able to pull. From a checkout
with Go, `go run ./cmd/preflight check-config my-values.yaml` does the same.

## Sites without internet access

The checker makes no calls to the internet. Copy its image into your own
registry, together with the Materialize images you plan to install, and set:

```yaml
image:
  registry: registry.example.com
imagePullSecrets: [my-pull-secret]       # for the checker's own image
config:
  inputs:
    registry: registry.example.com/materialize
    imagePullSecrets: [my-pull-secret]   # for the Materialize images
```

To build the image there, run `go mod vendor` first on a connected machine, and
pass `--build-arg BUILD_IMAGE=...` and `--build-arg BASE_IMAGE=...` to use
mirrored base images.

## What it does to your environment

**In the cluster** it creates test pods and one Secret in its own namespace, and
a test certificate if cert-manager is installed. All are removed at the end. The
pods run without root, extra privileges or host access. The one exception is
`run.swap.method: path`, which mounts the host directory you name.

**In the database** it creates one schema named `mz_preflight_` plus a run ID, and
drops it at the end. It does not read or change any other table.

**In the object store** it writes only under `mz_preflight_` plus a run ID, inside
the path you gave. It deletes what it wrote, old versions included if the key
allows it. It does not change bucket settings.

**Rights:** in its own namespace, it can manage pods, secrets, config maps and
certificates. Across the cluster it can only list nodes and pods, look up
namespaces, and ask what the installer is allowed to do. It cannot read secrets.
See [`rbac.yaml`](chart/mz-preflight/templates/rbac.yaml).

**Credentials** are masked in the log and in the report. The report does contain
host names, node names and the names you enter as owners.

If a run is stopped, it still cleans up. If it is killed, remove what is left
with:

```bash
docker run --rm -v "$PWD/secrets:/secrets:ro" \
  registry.example.com/materialize/mz-preflight:0.1.0 cleanup --secrets-dir /secrets
kubectl -n materialize-environment delete pods,secrets -l preflight.materialize.com/run
```

To remove the checker itself:

```bash
helm uninstall preflight --namespace materialize-environment
kubectl -n materialize-environment delete configmap preflight-report
kubectl -n materialize-environment delete secret mz-preflight
```

## Limits worth knowing

- **Swap speed** is measured by making a small pod swap its own memory. It needs
  working swap (SW-2 to SW-4). To measure the disk before swap is set up, use
  `run.swap.method: path` with a directory on that disk.
- **Kubelet settings** are worked out from how a pod behaves. Reading them
  directly would need much wider rights.
- **Read speed** can be flattered by the object store's memory cache.
- **The installer's rights** (K8-4) are checked when you name the person or
  account in `inputs.installer`. Otherwise, answer the question yourself.
- **Node bandwidth** (NW-3) is measured between nodes. OS-5 and OS-6 cover the
  speed to the object store.

## Development

```bash
go test ./...
helm lint chart/mz-preflight
```

Measuring (`internal/probe`, `internal/cluster`) is separate from rating
(`internal/evaluate`), so every rule can be tested without a cluster. The
defaults are in `internal/config/defaults.yaml`.
