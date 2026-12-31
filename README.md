# Materialize install preflight (beta)

Checks that an environment is ready for a self-managed Materialize install,
before you install anything. It covers Kubernetes, the nodes, swap, the metadata
database, object storage, the network, certificates and images. It also checks
that you have every value the install will ask for.

You get a rating for each component and one overall answer: **READY** or
**NOT READY**. Anything that could not be tested is reported as *not checked*,
never as a pass.

> **This checker is in beta.** Its checks and limits may still change. The speed
> limits are recommendations, and they have not yet been compared with measurements
> from a range of on-prem sites. Go over the result with your contact at Materialize
> before you install, and tell them if a result looks wrong. You can change
> every limit in the configuration.

## What you need

- A Kubernetes cluster, and rights to create a cluster role in it
- Helm 3.2 or later (or only Docker, see below)
- The URLs and credentials that Materialize will use for its metadata database
  and object store
- About 40 minutes. The load tests write up to 40 GiB of scratch data to the
  object store and delete it again. They also make the database write about
  7 GiB of write-ahead log, which goes to its replicas and its backup archive.
  `check-config` prints both amounts for your settings.

Run it when nothing important depends on the database or object store, because
the load tests will slow other users down.

## Run it with Helm

**1. Add Materialize's Helm repository.** The chart uses the image
`materialize/mz-preflight` from Docker Hub.

```bash
helm repo add materialize https://materializeinc.github.io/materialize
helm repo update materialize
```

Helm hides beta versions, so the commands below name the version. If your cluster
cannot pull from Docker Hub, see [Sites without internet access](#sites-without-internet-access).

**2. Create a namespace for the checker and put the credentials in a Secret
there.** The credentials do not pass through Helm.

```bash
kubectl create namespace mz-preflight
kubectl -n mz-preflight create secret generic mz-preflight \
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

Use a namespace that holds nothing else. The checker can start pods in it, and
whoever can do that can reach every Secret there. For the results to hold for
Materialize:

- Put the pull secret for the Materialize images in this namespace too.
- If the namespace where Materialize will run (`inputs.instanceNamespace`) has
  network policies, quotas or admission rules, give this one the same.
- If you name an `Issuer` or a TLS secret in the inputs, the Materialize
  namespace must exist already, because the checker looks for them there.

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

**3. Describe the install.** Get a file to fill in. It is the same as
[`examples/values.yaml`](examples/values.yaml):

```bash
docker run --rm materialize/mz-preflight:0.1.0-beta.1 example > my-values.yaml
```

Leave `image` as it is unless you use your own registry. The rest has two parts:

- `inputs`: the values the install will need, such as the Materialize version
  and the registry
- `answers`: facts a tool cannot measure, such as whether a database failover
  has been tested

**4. Run it.**

```bash
helm install preflight materialize/mz-preflight --version 0.1.0-beta.1 \
  --namespace mz-preflight -f my-values.yaml

kubectl -n mz-preflight wait --for=jsonpath='{.status.ready}'=1 job/preflight-1 --timeout=5m
kubectl -n mz-preflight logs -f job/preflight-1
```

**5. Save the report.** There are three versions: `report.html`, `report.json`
and `report.txt`.

```bash
kubectl -n mz-preflight get configmap preflight-report \
  -o jsonpath='{.data.report\.html}' > report.html
```

After you fix something, run it again:

```bash
helm upgrade preflight materialize/mz-preflight --version 0.1.0-beta.1 \
  --namespace mz-preflight -f my-values.yaml
```

Each run gets its own job: `preflight-2`, `preflight-3` and so on.

The report says IN PROGRESS until the run is over, and names the job it belongs
to. Check both before you rely on a saved report.

## Run it with Flux

A tool that applies the chart by itself needs three settings that plain Helm
does not. Argo CD needs only the first.

```yaml
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: preflight, namespace: mz-preflight}
spec:
  interval: 1h
  timeout: 10m
  chart:
    spec:
      chart: mz-preflight
      version: 0.1.0-beta.1
      sourceRef: {kind: HelmRepository, name: materialize}  # https://materializeinc.github.io/materialize
  install: {disableWaitForJobs: true}
  upgrade: {disableWaitForJobs: true}
  values:
    runId: run-1
    # ... and your own values
```

- **`runId`** names the run. Without it, every upgrade starts a new load test,
  including upgrades that Flux repeats on its own. With it, a new run starts only
  when you change it, for example to `run-2`. The job is then `preflight-run-2`.
- **`disableWaitForJobs`** keeps Flux from waiting for the job. Its default limit is
  5 minutes and a run takes about 40, so it would report a failure and might start
  over.
- **`failJobWhenNotReady`** should stay off, because the report has the answer.

A Kubernetes job cannot be changed once it exists. If you change the image, the
resources or another setting of the pod, change `runId` too, or the upgrade is
refused.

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
  materialize/mz-preflight:0.1.0-beta.1 run \
    --config /config.yaml --secrets-dir /secrets --kubeconfig /kubeconfig \
    --namespace mz-preflight \
    --image materialize/mz-preflight:0.1.0-beta.1 \
    --output-dir /report
```

The files in `./secrets` and the kubeconfig must be readable by user 65532, or
add `--user "$(id -u)"`. A kubeconfig that calls a helper program to sign in,
such as a cloud provider's, will not work, because the image contains nothing
else. Use Helm in that case.

The tests still run inside the cluster, in short-lived pods. The log starts with
the cluster and the kubeconfig context in use. The credentials the tests need are
copied to a Secret in the namespace, which is removed at the end.

If a kubeconfig is there but the cluster cannot be used, the run stops and tests
nothing. With no kubeconfig at all, only the database and object store are
tested, from the machine you are on. The rest is reported as not checked, so the
answer is NOT READY.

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
      - check: DB-6
        customer: "Name"
        materialize: "Name"
        limits: {diskGiB: 150}
        note: "larger disk arrives in March"
```

An acceptance covers what was agreed and nothing worse. If the warning is about a
number, `limits` holds the worst value both people accept, and a later run that is
worse warns again. If a speed is marked "far slower than recommended", the
entry also needs `farTooSlow: true`. The report prints the lines to use under each
warning.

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
docker run --rm materialize/mz-preflight:0.1.0-beta.1 defaults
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
    probe: {cpuLimit: "2"}               # if a quota or policy demands a CPU limit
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

Some other settings that sites often need:

- **Nodes.** `inputs.nodeSelector` and `inputs.tolerations` say where Materialize
  will run. Without a selector, control-plane nodes are left out, and IN-11 warns
  if Materialize's pods could still land there. A chosen node that cannot be used
  now fails IN-11.
- **Pod policies and quotas.** K8-9 asks Kubernetes, in a dry run that creates
  nothing, whether it would accept pods like Materialize's own. To try them in the
  namespaces Materialize will use, create those first and set
  `rbac.podAdmission: true` in the chart. This lets the checker create pods there,
  and so reach every Secret in them, so turn it off after the run. Without it the
  pods are tried in the checker's own namespace, which is a warning. With Docker,
  your own rights are used.
- **Your own certificate.** If you name a TLS secret in `inputs.tlsSecret`, K8-6 checks
  that the key fits, the dates, that it covers `inputs.hostnames`, and that it leads
  to a public CA or one in `ca-bundle.pem`.
- **A monitoring user** in the database: list it in
  `checks.DB-12.thresholds.ignoreUsers`.
- **A service mesh.** Put the annotation or label that turns the proxy off in the chart's
  `podAnnotations` or `podLabels`. They are added to the test pods too.
- **No cluster role allowed.** Set `rbac.clusterWide: false`. The database and the
  object store are still tested. What needs the node list is not checked.
- **A bucket that keeps old versions.** If the credentials cannot remove them, the
  load tests are skipped. Supply the restore credentials, or set
  `run.objectStorage.leaveOldVersions: true` to leave up to 40 GiB to your lifecycle
  rules.

Two safeguards apply. A setting that does not exist is an error, so a typo cannot
silently leave a default in place. And the report lists every limit, rule and
test setting that differs from the defaults. A shortened load test can fail or
warn, but it cannot fully pass.

## Check your file first

```bash
docker run --rm -v "$PWD/my-values.yaml:/c.yaml:ro" \
  materialize/mz-preflight:0.1.0-beta.1 check-config /c.yaml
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

To copy the image, for example with
[crane](https://github.com/google/go-containerregistry/tree/main/cmd/crane), and to
fetch the chart as a file that `helm install` accepts:

```bash
crane copy materialize/mz-preflight:0.1.0-beta.1 \
  registry.example.com/materialize/mz-preflight:0.1.0-beta.1
helm pull materialize/mz-preflight --version 0.1.0-beta.1
```

You can also build the image yourself. Name the platform of the cluster's nodes,
not of your own machine:

```bash
docker buildx build --platform linux/amd64 --build-arg VERSION=0.1.0-beta.1 \
  -t registry.example.com/materialize/mz-preflight:0.1.0-beta.1 --push .
```

To build it without internet access, run `go mod vendor` first on a connected machine, and
pass `--build-arg BUILD_IMAGE=...` and `--build-arg BASE_IMAGE=...` to use
mirrored base images.

## What it does to your environment

**In the cluster** it creates test pods in its own namespace, and a test
certificate if cert-manager is installed. A certificate from an `Issuer` is made in
the namespace of that `Issuer`. With Docker it also creates one Secret. All are
removed at the end. The
pods run without root, extra privileges or host access. The one exception is
`run.swap.method: path`, which mounts the host directory you name.

**In the database** it creates one schema named `mz_preflight_` plus a run ID, and
drops it at the end. It does not read or change any other table. The test stops if
the server has written 40 GiB of write-ahead log since it began
(`run.database.maxWriteGiB`).

**In the object store** it writes only under `mz-preflight-` plus a run ID, inside
the path you gave. It deletes what it wrote, old versions included if the key
allows it. It does not change bucket settings.

**Rights:** in its own namespace, the chart lets it manage pods and certificates,
write its report, and delete the Secret of its test certificate. Across the cluster
it can only list nodes and pods, look up namespaces, and ask what the installer is
allowed to do. In the Materialize namespace it can read the one TLS secret you name,
and create a test certificate if you name an `Issuer`. With `rbac.podAdmission` it can
also create pods in the operator and Materialize namespaces. It has no right to read other
Secrets directly, but because it can start pods, it could reach any Secret in its own
namespace. That is why it should have one to itself.
See [`rbac.yaml`](chart/mz-preflight/templates/rbac.yaml).

**Credentials** are masked in the log and in the report. The report does contain
host names, node names and the names you enter as owners.

If a run is stopped, it still cleans up. If it is killed, remove what is left
with:

```bash
docker run --rm -v "$PWD/secrets:/secrets:ro" \
  materialize/mz-preflight:0.1.0-beta.1 cleanup --secrets-dir /secrets
kubectl -n mz-preflight delete pods,secrets -l preflight.materialize.com/run
kubectl -n mz-preflight delete secret mz-preflight-test-cert --ignore-not-found
# With cert-manager:
kubectl -n mz-preflight delete certificates,issuers -l preflight.materialize.com/run
```

To remove the checker itself:

```bash
helm uninstall preflight --namespace mz-preflight
kubectl -n mz-preflight delete configmap preflight-report
kubectl -n mz-preflight delete secret mz-preflight
```

## Limits worth knowing

- **Swap speed** is measured by making a small pod swap its own memory. It needs
  working swap (SW-2 to SW-4). To measure the disk before swap is set up, use
  `run.swap.method: path` with a directory on that disk.
- **Kubelet settings** are worked out from how a pod behaves. Reading them
  directly would need much wider rights.
- **Pod admission** (K8-9) tries one pod of each kind, built like the operator
  chart's defaults. It does not add them up against a quota, and does not see
  settings you change in that chart.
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

After you change a dependency, run
`release/third-party-licenses.sh > THIRD_PARTY_LICENSES`. How to release is in
[`release/README.md`](release/README.md).

The database test needs a PostgreSQL server without anything of value on it. It is
skipped unless `PREFLIGHT_TEST_POSTGRES` holds an administrator's URL. CI runs it.

Measuring (`internal/probe`, `internal/cluster`) is separate from rating
(`internal/evaluate`), so every rule can be tested without a cluster. The
defaults are in `internal/config/defaults.yaml`.

## License

[Apache License 2.0](LICENSE). This covers the checker only. Materialize itself has
its own license. The licenses of the libraries in the image are in
[`THIRD_PARTY_LICENSES`](THIRD_PARTY_LICENSES).
