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

// LegacyRoleCleanupMode controls what the LegacyRoleCleaner does with the
// legacy roles it finds.
type LegacyRoleCleanupMode string

const (
	LegacyRoleCleanupOff    LegacyRoleCleanupMode = "off"
	LegacyRoleCleanupDryRun LegacyRoleCleanupMode = "dry-run"
	LegacyRoleCleanupDelete LegacyRoleCleanupMode = "delete"
)

func ParseLegacyRoleCleanupMode(s string) (LegacyRoleCleanupMode, error) {
	switch m := LegacyRoleCleanupMode(s); m {
	case LegacyRoleCleanupOff, LegacyRoleCleanupDryRun, LegacyRoleCleanupDelete:
		return m, nil
	}
	return "", fmt.Errorf("invalid legacy role cleanup mode %q, must be one of %q, %q or %q", s, LegacyRoleCleanupOff, LegacyRoleCleanupDryRun, LegacyRoleCleanupDelete)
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

	releaseLabel = "release.giantswarm.io/version"
	specField    = "spec"
)

// crossplaneNodeRolesRelease is the first release in which `cluster-aws`
// manages the control-plane and nodes roles with Crossplane. Clusters on
// older releases still use the legacy roles.
var crossplaneNodeRolesRelease = semver.MustParse("34.0.0")

// IAMAPI is the part of the IAM API the LegacyRoleCleaner uses.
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
)

// LegacyRoleCleaner deletes the `control-plane-<cluster>` and
// `nodes-<pool>-<cluster>` roles (and their instance profiles) that versions
// of this operator before release v34 created. Since v34, `cluster-aws`
// manages these roles with Crossplane under other names, and the legacy roles
// are left behind.
//
// A role is only deleted if all of the following hold:
//   - it carries the OwnedTag and the cluster tag, and no Crossplane tag,
//   - its name is the legacy name for the cluster in its cluster tag,
//   - no AWSMachineTemplate, AWSMachinePool or KarpenterMachinePool that is
//     not being deleted references it as instance profile,
//   - if the cluster still exists on this management cluster, it is on
//     release v34 or newer,
//   - AWS reports that the role was not used for at least MinUnusedAge (or,
//     if it was never used, it was created at least MinUnusedAge ago).
type LegacyRoleCleaner struct {
	// Reader reads from the API server directly.
	Reader           client.Reader
	IAMClientFactory IAMClientFactory
	Mode             LegacyRoleCleanupMode
	Interval         time.Duration
	MinUnusedAge     time.Duration
	// Now is used in tests. It defaults to time.Now.
	Now func() time.Time
}

// Start runs the cleanup once and then every Interval until ctx is cancelled.
// It implements manager.Runnable, so the manager only runs it on the leader.
func (r *LegacyRoleCleaner) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("legacy-role-cleaner").WithValues("mode", r.Mode)
	ctx = log.IntoContext(ctx, logger)

	if r.Mode == LegacyRoleCleanupOff {
		logger.Info("legacy role cleanup is off")
		return nil
	}

	ticker := time.NewTicker(r.Interval)
	defer ticker.Stop()
	for {
		result, err := r.Run(ctx)
		if err != nil {
			logger.Error(err, "legacy role cleanup failed", "deleted", result.Deleted, "kept", result.Kept)
		} else {
			logger.Info("legacy role cleanup finished", "deleted", result.Deleted, "kept", result.Kept)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// CleanupResult lists the roles a Run deleted (or would have deleted in
// dry-run mode) and the legacy roles it kept, by "<account>/<role>".
type CleanupResult struct {
	Deleted []string
	Kept    []string
}

type account struct {
	roleARN string
	region  string
}

// clusterInfo is what we know about the clusters on this management cluster.
type clusterInfo struct {
	// releases maps cluster names to their release version ("" if unknown).
	releases map[string]string
	// referencedProfiles are the instance profiles referenced by machine
	// templates and pools that are not being deleted.
	referencedProfiles map[string]bool
}

// Run looks for legacy roles in all AWS accounts used by clusters on this
// management cluster and deletes the ones that are safe to delete.
func (r *LegacyRoleCleaner) Run(ctx context.Context) (CleanupResult, error) {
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
		iamClient, err := r.IAMClientFactory(ctx, a.roleARN, a.region)
		if err != nil {
			errs = append(errs, fmt.Errorf("creating IAM client for %s: %w", a.roleARN, err))
			continue
		}
		l := log.FromContext(ctx).WithValues("identity", a.roleARN)
		if err := r.cleanAccount(log.IntoContext(ctx, l), iamClient, a, info, &result); err != nil {
			errs = append(errs, fmt.Errorf("account of %s: %w", a.roleARN, err))
		}
	}

	return result, errors.Join(errs...)
}

// accounts returns one entry per AWSClusterRoleIdentity used by an AWSCluster
// on this management cluster, with the region of one of its clusters.
func (r *LegacyRoleCleaner) accounts(ctx context.Context) ([]account, error) {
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
		result = append(result, account{roleARN: roleARN, region: region})
	}
	return result, nil
}

func (r *LegacyRoleCleaner) clusterInfo(ctx context.Context) (clusterInfo, error) {
	info := clusterInfo{releases: map[string]string{}, referencedProfiles: map[string]bool{}}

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
	return info, nil
}

func (r *LegacyRoleCleaner) cleanAccount(ctx context.Context, iamClient IAMAPI, a account, info clusterInfo, result *CleanupResult) error {
	logger := log.FromContext(ctx)

	paginator := iam.NewListRolesPaginator(iamClient, &iam.ListRolesInput{})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("listing roles: %w", err)
		}

		for _, listed := range page.Roles {
			name := aws.ToString(listed.RoleName)
			// ListRoles returns neither tags nor last usage, so we only get
			// roles whose name can be a legacy name.
			if !strings.HasPrefix(name, "control-plane-") && !strings.HasPrefix(name, "nodes-") {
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
			l := logger.WithValues("role", name)
			deletable, reason := r.isDeletable(out.Role, info)
			if !deletable {
				if reason != "" {
					l.Info("keeping legacy role", "reason", reason)
					result.Kept = append(result.Kept, id)
				}
				continue
			}

			if r.Mode != LegacyRoleCleanupDelete {
				l.Info("would delete legacy role (dry run)")
				result.Deleted = append(result.Deleted, id)
				continue
			}
			if err := deleteRole(ctx, iamClient, name); err != nil {
				return fmt.Errorf("deleting role %q: %w", name, err)
			}
			l.Info("deleted legacy role")
			result.Deleted = append(result.Deleted, id)
		}
	}
	return nil
}

// isDeletable decides whether role is a legacy role that is safe to delete.
// If it is not, reason says why a legacy role is kept, and is empty for roles
// that are not legacy roles of this operator at all.
func (r *LegacyRoleCleaner) isDeletable(role *iamtypes.Role, info clusterInfo) (bool, string) {
	name := aws.ToString(role.RoleName)

	owned := false
	cluster := ""
	for _, tag := range role.Tags {
		key := aws.ToString(tag.Key)
		switch {
		case key == crossplaneKindTag:
			return false, ""
		case key == OwnedTag:
			owned = true
		case strings.HasPrefix(key, ClusterTagPrefix):
			cluster = strings.TrimPrefix(key, ClusterTagPrefix)
		}
	}
	if !owned || cluster == "" {
		return false, ""
	}
	// The name alone is ambiguous (`nodes-a-b-c` could belong to cluster `c`
	// or `b-c`), so the cluster comes from the tag.
	isControlPlaneRole := name == "control-plane-"+cluster
	isNodesRole := strings.HasPrefix(name, "nodes-") && strings.HasSuffix(name, "-"+cluster)
	if !isControlPlaneRole && !isNodesRole {
		return false, ""
	}

	if info.referencedProfiles[name] {
		return false, "referenced as instance profile by a machine template or pool"
	}

	if release, exists := info.releases[cluster]; exists {
		v, err := semver.NewVersion(release)
		if err != nil {
			return false, fmt.Sprintf("cluster %q has no valid release label %q", cluster, release)
		}
		if v.LessThan(crossplaneNodeRolesRelease) {
			return false, fmt.Sprintf("cluster %q is on release %s, older than %s", cluster, v, crossplaneNodeRolesRelease)
		}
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
		return false, fmt.Sprintf("last used or created %s ago, less than %s", unused.Round(time.Hour), r.MinUnusedAge)
	}

	return true, ""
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

func (r *LegacyRoleCleaner) list(ctx context.Context, gvk schema.GroupVersionKind) ([]unstructured.Unstructured, error) {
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
