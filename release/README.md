# Releasing

The image goes to Docker Hub as `materialize/mz-preflight`. The chart goes to
Materialize's Helm repository, next to the operator's chart.

## Once, before the first release

1. Make this repository public. The release workflow refuses to run before that.
2. On Docker Hub, create the public repository `materialize/mz-preflight`. Use
   [`dockerhub.md`](dockerhub.md) as its description.
3. Create an access token that can push to that repository and nothing else.
4. In this repository's settings, create an environment named `release` with a
   required reviewer, and limit it to tags that match `v*`. Add the secrets
   `DOCKERHUB_USERNAME` and `DOCKERHUB_TOKEN` to it.

## Every release

1. Set `version` and `appVersion` in `chart/mz-preflight/Chart.yaml`, and the version
   in the README's commands. `release/check-version.sh` finds any you missed.
   Merge that.
2. Tag the merge commit and push the tag, for example `v0.1.0-beta.1`. After the
   reviewer approves, the workflow pushes the image and creates a GitHub release
   with the packaged chart. It never replaces a version that exists.
3. Publish the chart. This needs write access to `MaterializeInc/materialize`:

   ```bash
   gh release download v0.1.0-beta.1 --repo MaterializeInc/self-managed-preflight
   git clone --depth 1 --branch gh-pages https://github.com/MaterializeInc/materialize.git helm-repo
   release/add-chart.sh mz-preflight-0.1.0-beta.1.tgz helm-repo
   git -C helm-repo show -w       # besides spacing, only the new chart is added
   git -C helm-repo push origin gh-pages
   ```

   A person does this step on purpose. A token that can write to that repository
   does not belong in this one. The operator's own release indexes every package
   on that branch again, so it keeps this chart.
4. Try the README's Helm commands as a customer would.

## Beta

A version such as `0.1.0-beta.1` is a pre-release to Helm: people get it only
when they name the version or pass `--devel`. The word beta is also in the
report, the command line, the chart, the image and the guides. A comment at `Stage` in
`internal/report/report.go` lists what to change when the beta ends.
