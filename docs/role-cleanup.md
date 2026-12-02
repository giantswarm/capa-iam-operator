# Role cleanup

Earlier versions of capa-iam-operator created IAM roles for every CAPA cluster. Today `cluster-aws` and the apps get their roles from Crossplane under other names, and the operator's roles are left behind in the AWS accounts. That includes the roles of clusters that no longer exist.

The last version of the operator finds these roles and deletes them, with their instance profiles and policies.

## Roles it looks for

| Kind | Name created by the operator | Replaced by (Crossplane) | Replacement required | Created up to release |
|---|---|---|---|---|
| control-plane | `control-plane-<cluster>` | `<cluster>-control-plane` | yes | v33 |
| nodes | `nodes-<pool>-<cluster>` | `<cluster>-worker` | yes | v33 |
| bastion | `bastion-<cluster>`, `<cluster>-bastion` | – | – | v33 |
| route53 | `<cluster>-Route53Manager-Role` | `<cluster>-external-dns` | no | v34 |
| irsa | `<cluster>-irsa-role` | `<cluster>-external-dns` | no | v34 |
| cert-manager | `<cluster>-CertManager-Role` | `<cluster>-cert-manager` | no | v34 |
| alb-controller | `<cluster>-ALBController-Role` | `<cluster>-aws-load-balancer-controller-role` | no | v34 |
| ebs-csi-driver | `<cluster>-ebs-csi-driver-role` | `<cluster>-ebs-csi-driver` | no | v34 |
| efs-csi-driver | `<cluster>-efs-csi-driver-role` | `<cluster>-aws-efs-csi-driver-role` | no | v34 |
| cluster-autoscaler | `<cluster>-cluster-autoscaler-role` | `<cluster>-cluster-autoscaler` | no | v34 |

Every cluster has the node replacements. App replacements only exist if the app is installed and gets its role from Crossplane on the management cluster. Some apps get their role elsewhere.

## When a role is deleted

The operator runs every `--role-cleanup-interval` (default 1 hour). It looks in the AWS account of every `AWSClusterRoleIdentity` on the management cluster, assuming the identity's role. That includes identities no cluster uses any more, because that's where the roles of deleted clusters are left. If such an account can't be accessed, the operator logs it and skips it. It deletes a role only if **all** of the following hold:

1. The role is tagged `capi-iam-controller/owned` and `sigs.k8s.io/cluster-api-provider-aws/cluster/<cluster>`, which the operator put on every role it created. It has no `crossplane-kind` tag, and its name is one of the names above for that cluster.
2. No `AWSMachineTemplate`, `AWSMachinePool` or `KarpenterMachinePool` that isn't being deleted references it as instance profile.
3. If the cluster still exists on the management cluster:
   - The cluster is on a release in which the operator no longer created this kind of role (v34 for node roles, v35 for app roles).
   - The replacement is in place. The Crossplane `Role` (`roles.iam.aws.upbound.io`) whose external name is the replacement must be Ready. For node roles it must exist. For app roles it must be Ready if it exists.

   If the cluster isn't on the management cluster, but the account has a role named `<cluster>-control-plane` or `<cluster>-worker`, the role is kept. Accounts can be shared between management clusters, so the cluster may run on another one, and the operator there handles its roles.
4. AWS reports that the role wasn't used for at least `--role-min-unused-age` (default 30 days). A role that was never used must have been created at least that long ago. This also covers anything that uses the role outside CAPI and Crossplane. IAM in the AWS China regions doesn't report when a role was last used, so there the creation date is all the operator has.

Instance profiles are found with `ListInstanceProfilesForRole`. The operator deletes only an instance profile named like the role, which is one it created. It removes the role from any other instance profile and keeps that profile.

## Modes

The chart value `roleCleanup` (flag `--role-cleanup`) sets the mode:

| Value | Behaviour |
|---|---|
| `dry-run` (default) | Logs `would delete role` for each role it would delete, and `keeping role` with the reason for the operator's roles it keeps. Deletes nothing. |
| `delete` | Deletes the roles. |
| `off` | Doesn't look for roles. |

Each run logs a summary (`role cleanup finished`) with the roles it deleted (or would delete) and kept, as `<account>/<role>`.

## Permissions

The operator uses the role of the `AWSClusterRoleIdentity`, the `giantswarm-capa-controller-role` from [giantswarm-aws-account-prerequisites](https://github.com/giantswarm/giantswarm-aws-account-prerequisites). It needs these permissions:

- `iam:ListRoles` (mc-bootstrap policy)
- `iam:GetRole`, `iam:ListAttachedRolePolicies`, `iam:DetachRolePolicy`, `iam:ListRolePolicies`, `iam:DeleteRolePolicy`, `iam:DeleteRole` (iam-controller policy)
- `iam:ListInstanceProfilesForRole` (crossplane policy)
- `iam:RemoveRoleFromInstanceProfile`, `iam:DeleteInstanceProfile` (iam-controller policy)

Dry-run mode only calls `ListRoles` and `GetRole`.
