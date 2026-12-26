---
description: Deploy the operator to a local Kind cluster
---
This workflow sets up a local development environment and deploys the OpenBao Operator.

# Setup Cluster

Follow [Run the controller in Kind](../../website/content/contribute/setup.md#run-the-controller-in-kind)
to create a development cluster. Check that `kubectl config current-context` selects that cluster before you deploy.

# Preferred: Tilt local cluster loop

For repeated controller changes against a local cluster, use Tilt for rebuilds, deploys, and logs:

```bash
make tilt-up
```

Stop the session when finished:

```bash
make tilt-down
```

# Manual build and deploy

Build and deploy the operator to the current cluster:

```bash
make deploy
```

# Run Locally (Alternative)

If you prefer to run the controller locally outside the cluster (against the cluster):

```bash
make run-controller
```
