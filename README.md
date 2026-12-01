[![CircleCI](https://circleci.com/gh/giantswarm/capa-iam-operator.svg?style=shield)](https://circleci.com/gh/giantswarm/capa-iam-operator)

# capa-iam-operator

> [!WARNING]
> This operator is being retired and the repository will be archived.

capa-iam-operator used to create IAM roles for CAPA clusters: the control-plane and nodes roles, and the IRSA roles for external-dns, cert-manager, the AWS load balancer controller, the EBS and EFS CSI drivers and cluster-autoscaler.

These roles are no longer managed by this operator:

- Since release v34, `cluster-aws` manages the control-plane and nodes roles with Crossplane.
- The apps create their own IRSA roles.
- For clusters on release v35 or newer, earlier versions of this operator deleted the IRSA roles they had created. The roles of older clusters and of deleted clusters are left behind; see [Role cleanup](#role-cleanup).

## What it does now

The last version of the operator no longer creates or reconciles IAM roles. It removes the finalizers that earlier versions added (`capa-iam-operator.finalizers.giantswarm.io/*`) from `AWSCluster`, `AWSMachineTemplate`, `AWSMachinePool`, `KarpenterMachinePool`, `AWSManagedControlPlane` and `ConfigMap` objects, whether they are being deleted or not. It sweeps all namespaces once at start and then every `--sweep-interval` (default 10 minutes).

Once no object carries one of these finalizers any more, the operator can be uninstalled without blocking the deletion of any cluster. To check a management cluster:

```sh
for kind in awsclusters awsmachinetemplates awsmachinepools karpentermachinepools awsmanagedcontrolplanes configmaps; do
  kubectl get "$kind" -A -o json 2>/dev/null \
    | jq -r --arg kind "$kind" '.items[] | select(.metadata.finalizers // [] | any(startswith("capa-iam-operator.finalizers.giantswarm.io/"))) | "\($kind) \(.metadata.namespace)/\(.metadata.name)"'
done
```

An empty output means the operator can be removed.

## Role cleanup

The operator also deletes the IAM roles that earlier versions created (node roles and app IRSA roles), once their replacements are in place and they have been unused for 30 days. It runs in dry-run mode by default. See [docs/role-cleanup.md](docs/role-cleanup.md).
