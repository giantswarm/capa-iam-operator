package controllers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// RoleCleanupMode controls what the RoleCleaner does with the roles it finds.
type RoleCleanupMode string

const (
	RoleCleanupOff    RoleCleanupMode = "off"
	RoleCleanupDryRun RoleCleanupMode = "dry-run"
	RoleCleanupDelete RoleCleanupMode = "delete"
)

func ParseRoleCleanupMode(s string) (RoleCleanupMode, error) {
	switch m := RoleCleanupMode(s); m {
	case RoleCleanupOff, RoleCleanupDryRun, RoleCleanupDelete:
		return m, nil
	}
	return "", fmt.Errorf("invalid role cleanup mode %q, must be one of %q, %q or %q", s, RoleCleanupOff, RoleCleanupDryRun, RoleCleanupDelete)
}

const (
	// OwnedTag is the tag earlier versions of this operator put on every role
	// they created.
	OwnedTag = "capi-iam-controller/owned"
	// ClusterTagPrefix is followed by the cluster name in the CAPA cluster tag
	// earlier versions of this operator put on every role they created.
	ClusterTagPrefix = "sigs.k8s.io/cluster-api-provider-aws/cluster/"
	// crossplaneKindTag is set on roles managed by Crossplane.
	crossplaneKindTag = "crossplane-kind"
	// externalNameAnnotation holds the AWS name of a Crossplane managed
	// resource.
	externalNameAnnotation = "crossplane.io/external-name"

	releaseLabel = "release.giantswarm.io/version"
	specField    = "spec"
)

var (
	// nodeRolesRelease is the first release in which `cluster-aws` manages the
	// control-plane and nodes roles with Crossplane.
	nodeRolesRelease = semver.MustParse("34.0.0")
	// appRolesRelease is the first release for which this operator no longer
	// created the IRSA roles of the apps.
	appRolesRelease = semver.MustParse("35.0.0")
)

// roleKind is a kind of role earlier versions of this operator created.
type roleKind struct {
	name string
	// matches returns whether role is a role of this kind for cluster.
	matches func(role, cluster string) bool
	// replacement returns the name of the Crossplane-managed role that took
	// over, or "" if there is none.
	replacement func(cluster string) string
	// replacementRequired means that every cluster has the replacement. If
	// it is false, the replacement only exists if the app is installed and
	// gets its role from Crossplane on this management cluster.
	replacementRequired bool
	// lastRelease is the first release in which the operator no longer
	// created roles of this kind. A cluster on an older release may still use
	// them.
	lastRelease *semver.Version
}

func named(format string) func(string, string) bool {
	return func(role, cluster string) bool { return role == fmt.Sprintf(format, cluster) }
}

func replacedBy(format string) func(string) string {
	return func(cluster string) string { return fmt.Sprintf(format, cluster) }
}

// roleKinds are all kinds of roles earlier versions of this operator created.
var roleKinds = []roleKind{
	{
		name:                "control-plane",
		matches:             named("control-plane-%s"),
		replacement:         replacedBy("%s-control-plane"),
		replacementRequired: true,
		lastRelease:         nodeRolesRelease,
	},
	{
		name: "nodes",
		// `nodes-<pool>-<cluster>`.
		matches: func(role, cluster string) bool {
			return strings.HasPrefix(role, "nodes-") && strings.HasSuffix(role, "-"+cluster) && len(role) > len("nodes-")+len(cluster)+1
		},
		replacement:         replacedBy("%s-worker"),
		replacementRequired: true,
		lastRelease:         nodeRolesRelease,
	},
	{
		name: "bastion",
		matches: func(role, cluster string) bool {
			return role == "bastion-"+cluster || role == cluster+"-bastion"
		},
		replacement: func(string) string { return "" },
		lastRelease: nodeRolesRelease,
	},
	{name: "route53", matches: named("%s-Route53Manager-Role"), replacement: replacedBy("%s-external-dns"), lastRelease: appRolesRelease},
	{name: "irsa", matches: named("%s-irsa-role"), replacement: replacedBy("%s-external-dns"), lastRelease: appRolesRelease},
	{name: "cert-manager", matches: named("%s-CertManager-Role"), replacement: replacedBy("%s-cert-manager"), lastRelease: appRolesRelease},
	{name: "alb-controller", matches: named("%s-ALBController-Role"), replacement: replacedBy("%s-aws-load-balancer-controller-role"), lastRelease: appRolesRelease},
	{name: "ebs-csi-driver", matches: named("%s-ebs-csi-driver-role"), replacement: replacedBy("%s-ebs-csi-driver"), lastRelease: appRolesRelease},
	{name: "efs-csi-driver", matches: named("%s-efs-csi-driver-role"), replacement: replacedBy("%s-aws-efs-csi-driver-role"), lastRelease: appRolesRelease},
	{name: "cluster-autoscaler", matches: named("%s-cluster-autoscaler-role"), replacement: replacedBy("%s-cluster-autoscaler"), lastRelease: appRolesRelease},
}

// mayBeOperatorRole returns whether a role name can belong to one of the
// roleKinds, for some cluster. ListRoles returns neither tags nor last usage,
// so this keeps us from getting every role in the account.
func mayBeOperatorRole(name string) bool {
	for _, prefix := range []string{"control-plane-", "nodes-", "bastion-"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	for _, suffix := range []string{"-bastion", "-Route53Manager-Role", "-irsa-role", "-CertManager-Role", "-ALBController-Role", "-ebs-csi-driver-role", "-efs-csi-driver-role", "-cluster-autoscaler-role"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// IAMAPI is the part of the IAM API the RoleCleaner uses.
type IAMAPI interface {
	iam.ListRolesAPIClient
	iam.ListAttachedRolePoliciesAPIClient
	iam.ListRolePoliciesAPIClient
	iam.ListInstanceProfilesForRoleAPIClient

	GetRole(ctx context.Context, params *iam.GetRoleInput, optFns ...func(*iam.Options)) (*iam.GetRoleOutput, error)
	DetachRolePolicy(ctx context.Context, params *iam.DetachRolePolicyInput, optFns ...func(*iam.Options)) (*iam.DetachRolePolicyOutput, error)
	DeleteRolePolicy(ctx context.Context, params *iam.DeleteRolePolicyInput, optFns ...func(*iam.Options)) (*iam.DeleteRolePolicyOutput, error)
	RemoveRoleFromInstanceProfile(ctx context.Context, params *iam.RemoveRoleFromInstanceProfileInput, optFns ...func(*iam.Options)) (*iam.RemoveRoleFromInstanceProfileOutput, error)
	DeleteInstanceProfile(ctx context.Context, params *iam.DeleteInstanceProfileInput, optFns ...func(*iam.Options)) (*iam.DeleteInstanceProfileOutput, error)
	DeleteRole(ctx context.Context, params *iam.DeleteRoleInput, optFns ...func(*iam.Options)) (*iam.DeleteRoleOutput, error)
}

// IAMClientFactory returns an IAM client that assumes roleARN, using region to
// pick the AWS partition.
type IAMClientFactory func(ctx context.Context, roleARN, region string) (IAMAPI, error)

var (
	awsClusterGVK         = capaInfrastructure.WithKind("AWSCluster")
	awsClusterIdentityGVK = capaInfrastructure.WithKind("AWSClusterRoleIdentity")
	clusterGVK            = schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta1", Kind: "Cluster"}
	crossplaneRoleGVK     = schema.GroupVersionKind{Group: "iam.aws.upbound.io", Version: "v1beta1", Kind: "Role"}
)

// RoleCleaner deletes the IAM roles, with their instance profiles and
// policies, that earlier versions of this operator created (see roleKinds):
// the node roles of clusters created before release v34 and the IRSA roles of
// the apps. `cluster-aws` and the apps now get their roles from Crossplane
// under other names, and the operator's roles are left behind, also for
// clusters that no longer exist.
//
// A role is only deleted if all of the following hold:
//   - it carries the OwnedTag and the cluster tag, and no Crossplane tag,
//   - its name is the name of one of the roleKinds for the cluster in its
//     cluster tag,
//   - no AWSMachineTemplate, AWSMachinePool or KarpenterMachinePool that is
//     not being deleted references it as instance profile,
//   - if the cluster still exists on this management cluster:
//   - it is on a release in which the operator no longer created the role,
//   - the Crossplane-managed replacement role is Ready. For the node roles,
//     it must exist; for the app roles, it must be Ready if it exists (an app
//     may not be installed, or may get its role elsewhere),
//   - AWS reports that the role was not used for at least MinUnusedAge (or,
//     if it was never used, it was created at least MinUnusedAge ago).
type RoleCleaner struct {
	// Reader reads from the API server directly.
	Reader           client.Reader
	IAMClientFactory IAMClientFactory
	Mode             RoleCleanupMode
	Interval         time.Duration
	MinUnusedAge     time.Duration
	// Now is used in tests. It defaults to time.Now.
	Now func() time.Time
}

// Start runs the cleanup once and then every Interval until ctx is cancelled.
// It implements manager.Runnable, so the manager only runs it on the leader.
func (r *RoleCleaner) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("role-cleaner").WithValues("mode", r.Mode)
	ctx = log.IntoContext(ctx, logger)

	if r.Mode == RoleCleanupOff {
		logger.Info("role cleanup is off")
		return nil
	}

	ticker := time.NewTicker(r.Interval)
	defer ticker.Stop()
	for {
		result, err := r.Run(ctx)
		if err != nil {
			logger.Error(err, "role cleanup failed", "deleted", result.Deleted, "kept", result.Kept)
		} else {
			logger.Info("role cleanup finished", "deleted", result.Deleted, "kept", result.Kept)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// CleanupResult lists the roles a Run deleted (or would have deleted in
// dry-run mode) and the operator's roles it kept, by "<account>/<role>".
type CleanupResult struct {
	Deleted []string
	Kept    []string
}

type account struct {
	roleARN string
	region  string
	// referenced is whether an AWSCluster on this management cluster uses
	// the account. Accounts no cluster uses any more are cleaned up too,
	// because that is where the roles of deleted clusters are left.
	referenced bool
}

// clusterInfo is what we know about the clusters on this management cluster.
type clusterInfo struct {
	// releases maps cluster names to their release version ("" if unknown).
	releases map[string]string
	// referencedProfiles are the instance profiles referenced by machine
	// templates and pools that are not being deleted.
	referencedProfiles map[string]bool
	// crossplaneRoles maps the AWS names of Crossplane-managed roles to
	// whether they are Ready.
	crossplaneRoles map[string]bool
}

// Run looks for the operator's roles in all AWS accounts used by clusters on
// this management cluster and deletes the ones that are safe to delete.
func (r *RoleCleaner) Run(ctx context.Context) (CleanupResult, error) {
	var result CleanupResult

	accounts, err := r.accounts(ctx)
	if err != nil {
		return result, err
	}
	info, err := r.clusterInfo(ctx)
	if err != nil {
		return result, err
	}

	var errs []error
	for _, a := range accounts {
		l := log.FromContext(ctx).WithValues("identity", a.roleARN)
		err := r.cleanIdentityAccount(log.IntoContext(ctx, l), a, info, &result)
		if err != nil && !a.referenced {
			// An identity no cluster uses may point to an account we can
			// no longer access. That is not worth failing the run.
			l.Info("skipping account of an identity no cluster uses", "error", err.Error())
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("account of %s: %w", a.roleARN, err))
		}
	}

	return result, errors.Join(errs...)
}

// accounts returns one entry per AWS account of the AWSClusterRoleIdentities
// on this management cluster. Accounts used by an AWSCluster get the region of
// one of their clusters, the others the region of any cluster on this
// management cluster, which is enough to pick the AWS partition.
func (r *RoleCleaner) accounts(ctx context.Context) ([]account, error) {
	awsClusters, err := r.list(ctx, awsClusterGVK)
	if err != nil {
		return nil, fmt.Errorf("listing AWSClusters: %w", err)
	}

	var result []account
	seen := map[string]bool{}
	for _, c := range awsClusters {
		identityKind, _, _ := unstructured.NestedString(c.Object, specField, "identityRef", "kind")
		identityName, _, _ := unstructured.NestedString(c.Object, specField, "identityRef", "name")
		region, _, _ := unstructured.NestedString(c.Object, specField, "region")
		if identityKind != awsClusterIdentityGVK.Kind || identityName == "" || region == "" {
			continue
		}

		identity := &unstructured.Unstructured{}
		identity.SetGroupVersionKind(awsClusterIdentityGVK)
		err := r.Reader.Get(ctx, client.ObjectKey{Name: identityName}, identity)
		if k8serrors.IsNotFound(err) {
			log.FromContext(ctx).Info("AWSClusterRoleIdentity not found, skipping", "identity", identityName, "awscluster", client.ObjectKeyFromObject(&c))
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("getting AWSClusterRoleIdentity %q: %w", identityName, err)
		}
		roleARN, _, _ := unstructured.NestedString(identity.Object, specField, "roleARN")
		if roleARN == "" || seen[roleARN] {
			continue
		}
		seen[roleARN] = true
		result = append(result, account{roleARN: roleARN, region: region, referenced: true})
	}

	if len(result) == 0 {
		return result, nil
	}
	defaultRegion := result[0].region
	identities, err := r.list(ctx, awsClusterIdentityGVK)
	if err != nil {
		return nil, fmt.Errorf("listing AWSClusterRoleIdentities: %w", err)
	}
	for _, identity := range identities {
		roleARN, _, _ := unstructured.NestedString(identity.Object, specField, "roleARN")
		if roleARN == "" || seen[roleARN] {
			continue
		}
		seen[roleARN] = true
		result = append(result, account{roleARN: roleARN, region: defaultRegion})
	}
	return result, nil
}

func (r *RoleCleaner) clusterInfo(ctx context.Context) (clusterInfo, error) {
	info := clusterInfo{releases: map[string]string{}, referencedProfiles: map[string]bool{}, crossplaneRoles: map[string]bool{}}

	clusters, err := r.list(ctx, clusterGVK)
	if err != nil {
		return info, fmt.Errorf("listing Clusters: %w", err)
	}
	for _, c := range clusters {
		info.releases[c.GetName()] = c.GetLabels()[releaseLabel]
	}

	profileFields := map[schema.GroupVersionKind][]string{
		capaInfrastructure.WithKind("AWSMachineTemplate"):     {specField, "template", specField, "iamInstanceProfile"},
		capaInfrastructure.WithKind("AWSMachinePool"):         {specField, "awsLaunchTemplate", "iamInstanceProfile"},
		karpenterMachinePool.WithKind("KarpenterMachinePool"): {specField, "ec2NodeClass", "instanceProfile"},
	}
	for gvk, field := range profileFields {
		objects, err := r.list(ctx, gvk)
		if isNotServed(err) {
			continue
		}
		if err != nil {
			return info, fmt.Errorf("listing %s: %w", gvk.Kind, err)
		}
		for _, o := range objects {
			if o.GetDeletionTimestamp() != nil {
				continue
			}
			if profile, _, _ := unstructured.NestedString(o.Object, field...); profile != "" {
				info.referencedProfiles[profile] = true
			}
		}
	}

	// Without Crossplane, no replacement counts as Ready, so no role of an
	// existing cluster with a required replacement is deleted.
	roles, err := r.list(ctx, crossplaneRoleGVK)
	if err != nil && !isNotServed(err) {
		return info, fmt.Errorf("listing Crossplane roles: %w", err)
	}
	for _, role := range roles {
		name := role.GetAnnotations()[externalNameAnnotation]
		if name == "" {
			name = role.GetName()
		}
		info.crossplaneRoles[name] = isReady(role)
	}

	return info, nil
}

func isReady(o unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, c := range conditions {
		condition, ok := c.(map[string]any)
		if ok && condition["type"] == "Ready" {
			return condition["status"] == "True"
		}
	}
	return false
}

func (r *RoleCleaner) cleanIdentityAccount(ctx context.Context, a account, info clusterInfo, result *CleanupResult) error {
	iamClient, err := r.IAMClientFactory(ctx, a.roleARN, a.region)
	if err != nil {
		return fmt.Errorf("creating IAM client: %w", err)
	}
	return r.cleanAccount(ctx, iamClient, a, info, result)
}

func (r *RoleCleaner) cleanAccount(ctx context.Context, iamClient IAMAPI, a account, info clusterInfo, result *CleanupResult) error {
	logger := log.FromContext(ctx)

	// All role names first: whether a role may be deleted can depend on the
	// other roles in the account.
	var names []string
	accountRoles := map[string]bool{}
	paginator := iam.NewListRolesPaginator(iamClient, &iam.ListRolesInput{})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("listing roles: %w", err)
		}
		for _, listed := range page.Roles {
			name := aws.ToString(listed.RoleName)
			names = append(names, name)
			accountRoles[name] = true
		}
	}

	for _, name := range names {
		if !mayBeOperatorRole(name) {
			continue
		}
		out, err := iamClient.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
		if isNoSuchEntity(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("getting role %q: %w", name, err)
		}

		id := fmt.Sprintf("%s/%s", accountID(a.roleARN), name)
		kind, deletable, reason := r.isDeletable(out.Role, info, accountRoles)
		if kind == nil {
			continue
		}
		l := logger.WithValues("role", name, "kind", kind.name)
		if !deletable {
			l.Info("keeping role", "reason", reason)
			result.Kept = append(result.Kept, id)
			continue
		}

		if r.Mode != RoleCleanupDelete {
			l.Info("would delete role (dry run)")
			result.Deleted = append(result.Deleted, id)
			continue
		}
		if err := deleteRole(ctx, iamClient, name); err != nil {
			return fmt.Errorf("deleting role %q: %w", name, err)
		}
		l.Info("deleted role")
		result.Deleted = append(result.Deleted, id)
	}
	return nil
}

// isDeletable decides whether role is a role of this operator that is safe to
// delete. accountRoles are the names of all roles in its account. kind is nil
// if the role is not one of this operator's roles at all. Otherwise, if the
// role is not deletable, reason says why it is kept.
func (r *RoleCleaner) isDeletable(role *iamtypes.Role, info clusterInfo, accountRoles map[string]bool) (kind *roleKind, deletable bool, reason string) {
	name := aws.ToString(role.RoleName)

	owned := false
	cluster := ""
	for _, tag := range role.Tags {
		key := aws.ToString(tag.Key)
		switch {
		case key == crossplaneKindTag:
			return nil, false, ""
		case key == OwnedTag:
			owned = true
		case strings.HasPrefix(key, ClusterTagPrefix):
			cluster = strings.TrimPrefix(key, ClusterTagPrefix)
		}
	}
	if !owned || cluster == "" {
		return nil, false, ""
	}
	// The name alone is ambiguous (`nodes-a-b-c` could belong to cluster `c`
	// or `b-c`), so the cluster comes from the tag.
	for i := range roleKinds {
		if roleKinds[i].matches(name, cluster) {
			kind = &roleKinds[i]
			break
		}
	}
	if kind == nil {
		return nil, false, ""
	}

	if info.referencedProfiles[name] {
		return kind, false, "referenced as instance profile by a machine template or pool"
	}

	if release, exists := info.releases[cluster]; exists {
		v, err := semver.NewVersion(release)
		if err != nil {
			return kind, false, fmt.Sprintf("cluster %q has no valid release label %q", cluster, release)
		}
		if v.LessThan(kind.lastRelease) {
			return kind, false, fmt.Sprintf("cluster %q is on release %s, older than %s", cluster, v, kind.lastRelease)
		}

		if replacement := kind.replacement(cluster); replacement != "" {
			ready, found := info.crossplaneRoles[replacement]
			switch {
			case !found && kind.replacementRequired:
				return kind, false, fmt.Sprintf("replacement role %q not found", replacement)
			case found && !ready:
				return kind, false, fmt.Sprintf("replacement role %q is not Ready", replacement)
			}
		}
	} else if accountRoles[cluster+"-control-plane"] || accountRoles[cluster+"-worker"] {
		// Accounts can be shared between management clusters. The cluster
		// is not on this one, but its Crossplane roles exist, so it may run
		// on another one. Leave its roles to the operator there.
		return kind, false, fmt.Sprintf("cluster %q is not on this management cluster, but its roles %q or %q exist; it may run on another management cluster", cluster, cluster+"-control-plane", cluster+"-worker")
	}

	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	lastActivity := aws.ToTime(role.CreateDate)
	if role.RoleLastUsed != nil && role.RoleLastUsed.LastUsedDate != nil {
		lastActivity = aws.ToTime(role.RoleLastUsed.LastUsedDate)
	}
	if unused := now().Sub(lastActivity); unused < r.MinUnusedAge {
		return kind, false, fmt.Sprintf("last used or created %s ago, less than %s", unused.Round(time.Hour), r.MinUnusedAge)
	}

	return kind, true, ""
}

// deleteRole removes the role from its instance profiles, deletes the
// instance profiles named like the role (the ones this operator created),
// removes its policies and deletes it.
func deleteRole(ctx context.Context, iamClient IAMAPI, name string) error {
	logger := log.FromContext(ctx)

	profiles := iam.NewListInstanceProfilesForRolePaginator(iamClient, &iam.ListInstanceProfilesForRoleInput{RoleName: aws.String(name)})
	for profiles.HasMorePages() {
		page, err := profiles.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("listing instance profiles: %w", err)
		}
		for _, p := range page.InstanceProfiles {
			profile := aws.ToString(p.InstanceProfileName)
			_, err := iamClient.RemoveRoleFromInstanceProfile(ctx, &iam.RemoveRoleFromInstanceProfileInput{InstanceProfileName: aws.String(profile), RoleName: aws.String(name)})
			if err != nil && !isNoSuchEntity(err) {
				return fmt.Errorf("removing role from instance profile %q: %w", profile, err)
			}
			if profile != name {
				logger.Info("removed role from instance profile not created by this operator, keeping the profile", "instance_profile", profile)
				continue
			}
			_, err = iamClient.DeleteInstanceProfile(ctx, &iam.DeleteInstanceProfileInput{InstanceProfileName: aws.String(profile)})
			if err != nil && !isNoSuchEntity(err) {
				return fmt.Errorf("deleting instance profile %q: %w", profile, err)
			}
		}
	}

	attached := iam.NewListAttachedRolePoliciesPaginator(iamClient, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(name)})
	for attached.HasMorePages() {
		page, err := attached.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("listing attached policies: %w", err)
		}
		for _, p := range page.AttachedPolicies {
			_, err := iamClient.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: aws.String(name), PolicyArn: p.PolicyArn})
			if err != nil && !isNoSuchEntity(err) {
				return fmt.Errorf("detaching policy %q: %w", aws.ToString(p.PolicyArn), err)
			}
		}
	}

	inline := iam.NewListRolePoliciesPaginator(iamClient, &iam.ListRolePoliciesInput{RoleName: aws.String(name)})
	for inline.HasMorePages() {
		page, err := inline.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("listing inline policies: %w", err)
		}
		for _, p := range page.PolicyNames {
			_, err := iamClient.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: aws.String(name), PolicyName: aws.String(p)})
			if err != nil && !isNoSuchEntity(err) {
				return fmt.Errorf("deleting inline policy %q: %w", p, err)
			}
		}
	}

	_, err := iamClient.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String(name)})
	if err != nil && !isNoSuchEntity(err) {
		return err
	}
	return nil
}

func (r *RoleCleaner) list(ctx context.Context, gvk schema.GroupVersionKind) ([]unstructured.Unstructured, error) {
	var result []unstructured.Unstructured
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	opts := []client.ListOption{client.Limit(listPageSize)}
	for {
		if err := r.Reader.List(ctx, list, opts...); err != nil {
			return nil, err
		}
		result = append(result, list.Items...)
		if list.GetContinue() == "" {
			return result, nil
		}
		opts = []client.ListOption{client.Limit(listPageSize), client.Continue(list.GetContinue())}
	}
}

func isNoSuchEntity(err error) bool {
	var notFound *iamtypes.NoSuchEntityException
	return errors.As(err, &notFound)
}

// accountID returns the account ID of an IAM role ARN, or the ARN if it
// cannot be parsed.
func accountID(roleARN string) string {
	// arn:<partition>:iam::<account>:role/<name>
	parts := strings.SplitN(roleARN, ":", 6)
	if len(parts) == 6 && parts[4] != "" {
		return parts[4]
	}
	return roleARN
}
