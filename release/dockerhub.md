# Materialize install preflight (beta)

Checks that an environment is ready for a self-managed Materialize install:
Kubernetes, nodes, swap, the metadata database, object storage, the network and
certificates. It rates each part and gives one answer, READY or NOT READY.

**This checker is in beta.** Its checks and limits may still change. Go over the
result with your contact at Materialize before you install.

The full test puts load on your database and object store for about 40 minutes.
Read the instructions first:
<https://github.com/MaterializeInc/self-managed-preflight>

There is no `latest` tag. Name a version, such as `0.1.0-beta.1`.

License: Apache 2.0. Third-party licenses are in `/licenses` in the image.
