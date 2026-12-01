[![CircleCI](https://circleci.com/gh/giantswarm/capa-iam-operator.svg?style=shield)](https://circleci.com/gh/giantswarm/capa-iam-operator)

# capa-iam-operator

> [!WARNING]
> This operator is being retired and the repository will be archived.

capa-iam-operator used to create IAM roles for CAPA clusters: the control-plane and nodes roles, and the IRSA roles for external-dns, cert-manager, the AWS load balancer controller, the EBS and EFS CSI drivers and cluster-autoscaler.

These roles are no longer managed by this operator:

- Since release v34, `cluster-aws` manages the control-plane and nodes roles with Crossplane.
- The apps create their own IRSA roles.
- For clusters on release v35 or newer, earlier versions of this operator deleted the IRSA roles they had created.

## What it does now

The last version of the operator does not touch IAM at all. It only removes the finalizers that earlier versions added (`capa-iam-operator.finalizers.giantswarm.io/*`) from `AWSCluster`, `AWSMachineTemplate`, `AWSMachinePool`, `KarpenterMachinePool`, `AWSManagedControlPlane` and `ConfigMap` objects, whether they are being deleted or not. It sweeps all namespaces once at start and then every `--sweep-interval` (default 10 minutes).

Once no object carries one of these finalizers any more, the operator can be uninstalled without blocking the deletion of any cluster. To check a management cluster:

```sh
for kind in awsclusters awsmachinetemplates awsmachinepools karpentermachinepools awsmanagedcontrolplanes configmaps; do
  kubectl get "$kind" -A -o json 2>/dev/null \
    | jq -r --arg kind "$kind" '.items[] | select(.metadata.finalizers // [] | any(startswith("capa-iam-operator.finalizers.giantswarm.io/"))) | "\($kind) \(.metadata.namespace)/\(.metadata.name)"'
done
```

An empty output means the operator can be removed.

## Legacy node roles

Before release v34 the operator created the node roles itself, named `control-plane-<cluster>` and `nodes-<pool>-<cluster>`. Since v34 `cluster-aws` creates its own roles under other names (`<cluster>-control-plane`, `<cluster>-worker`), and the legacy roles were left behind in the AWS accounts.

The operator looks for these roles every `--legacy-role-cleanup-interval` (default 1 hour) in every AWS account used by an `AWSCluster` on the management cluster. It assumes the role of the cluster's `AWSClusterRoleIdentity`. It deletes a role, with its instance profile and policies, only if all of the following hold:

- The role is tagged `capi-iam-controller/owned` and `sigs.k8s.io/cluster-api-provider-aws/cluster/<cluster>`, has no `crossplane-kind` tag, and its name is the legacy name for that cluster.
- No `AWSMachineTemplate`, `AWSMachinePool` or `KarpenterMachinePool` that isn't being deleted references it as instance profile.
- If the cluster still exists on the management cluster, it is on release v34 or newer.
- AWS reports that the role wasn't used for at least `--legacy-role-min-unused-age` (default 30 days). A role that was never used must have been created at least that long ago.

The chart value `legacyRoleCleanup` sets the mode:

| Value | Behaviour |
|---|---|
| `dry-run` (default) | Logs `would delete legacy role` for each role it would delete, and `keeping legacy role` with the reason for legacy roles it keeps. Deletes nothing. |
| `delete` | Deletes the roles. |
| `off` | Doesn't look for legacy roles. |

Each run logs a summary with the roles it deleted (or would delete) and kept.
