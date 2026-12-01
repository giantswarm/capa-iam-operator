package controllers_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	capa "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capi "sigs.k8s.io/cluster-api/api/v1beta1"

	"github.com/giantswarm/capa-iam-operator/v3/controllers"
)

var _ = Describe("LegacyRoleCleaner", func() {
	var (
		ctx       context.Context
		namespace string
		now       time.Time
		// cluster is the name of a cluster whose legacy roles are in the
		// fake account. It is unique per spec, because envtest objects of
		// other specs are visible to the cleaner too.
		cluster  string
		roleARN  string
		account  *fakeIAM
		accounts map[string]*fakeIAM
		cleaner  *controllers.LegacyRoleCleaner
	)

	SetupNamespaceBeforeAfterEach(&namespace)

	BeforeEach(func() {
		ctx = context.Background()
		now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		cluster = "c" + uuid.NewString()[:8]
		roleARN = fmt.Sprintf("arn:aws:iam::123456789012:role/%s-identity", cluster)
		account = newFakeIAM()
		accounts = map[string]*fakeIAM{roleARN: account}

		cleaner = &controllers.LegacyRoleCleaner{
			Reader: k8sClient,
			IAMClientFactory: func(_ context.Context, arn, _ string) (controllers.IAMAPI, error) {
				if a, ok := accounts[arn]; ok {
					return a, nil
				}
				// Accounts of other specs' objects: empty.
				return newFakeIAM(), nil
			},
			Mode:         controllers.LegacyRoleCleanupDelete,
			MinUnusedAge: 30 * 24 * time.Hour,
			Now:          func() time.Time { return now },
		}

		// An AWSCluster using the account, so the cleaner looks into it. Its
		// Cluster is created by the specs that need it.
		identity := &capa.AWSClusterRoleIdentity{
			ObjectMeta: metav1.ObjectMeta{Name: cluster},
			Spec: capa.AWSClusterRoleIdentitySpec{
				AWSRoleSpec: capa.AWSRoleSpec{RoleArn: roleARN},
				SourceIdentityRef: &capa.AWSIdentityReference{
					Kind: capa.ControllerIdentityKind,
					Name: "default",
				},
			},
		}
		Expect(k8sClient.Create(ctx, identity)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(context.Background(), identity)).To(Succeed()) })

		awsCluster := &capa.AWSCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "other-" + cluster, Namespace: namespace},
			Spec: capa.AWSClusterSpec{
				Region:      "eu-west-1",
				IdentityRef: &capa.AWSIdentityReference{Kind: capa.ClusterRoleIdentityKind, Name: cluster},
			},
		}
		Expect(k8sClient.Create(ctx, awsCluster)).To(Succeed())
	})

	daysAgo := func(days int) *time.Time {
		t := now.Add(-time.Duration(days) * 24 * time.Hour)
		return &t
	}

	ownedTags := func(clusterName string) []iamtypes.Tag {
		return []iamtypes.Tag{
			{Key: aws.String(controllers.OwnedTag), Value: aws.String("")},
			{Key: aws.String(controllers.ClusterTagPrefix + clusterName), Value: aws.String("owned")},
		}
	}

	createCluster := func(name, release string) {
		c := &capi.Cluster{ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{"release.giantswarm.io/version": release},
		}}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
	}

	It("deletes unused legacy roles of a deleted cluster with their instance profiles and policies", func() {
		cp := "control-plane-" + cluster
		nodes := "nodes-pool0-" + cluster
		account.addRole(cp, ownedTags(cluster), daysAgo(400), daysAgo(200))
		account.addRole(nodes, ownedTags(cluster), daysAgo(400), nil)
		account.instanceProfiles[cp] = []string{cp}
		account.instanceProfiles[nodes] = []string{nodes}
		account.attached[cp] = []string{"arn:aws:iam::aws:policy/Managed"}
		account.inline[nodes] = []string{"nodes-policy"}

		result, err := cleaner.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Deleted).To(ConsistOf("123456789012/"+cp, "123456789012/"+nodes))
		Expect(account.roleNames()).To(BeEmpty())
		Expect(account.deletedProfiles).To(ConsistOf(cp, nodes))
		Expect(account.attached[cp]).To(BeEmpty())
		Expect(account.inline[nodes]).To(BeEmpty())
	})

	It("only reports the roles in dry-run mode", func() {
		cp := "control-plane-" + cluster
		account.addRole(cp, ownedTags(cluster), daysAgo(400), daysAgo(200))
		cleaner.Mode = controllers.LegacyRoleCleanupDryRun

		result, err := cleaner.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Deleted).To(ConsistOf("123456789012/" + cp))
		Expect(account.roleNames()).To(ConsistOf(cp))
	})

	It("keeps roles that were used recently", func() {
		cp := "control-plane-" + cluster
		account.addRole(cp, ownedTags(cluster), daysAgo(400), daysAgo(3))
		nodes := "nodes-pool0-" + cluster
		// Never used, but created recently.
		account.addRole(nodes, ownedTags(cluster), daysAgo(5), nil)

		result, err := cleaner.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Deleted).To(BeEmpty())
		Expect(result.Kept).To(ConsistOf("123456789012/"+cp, "123456789012/"+nodes))
		Expect(account.roleNames()).To(ConsistOf(cp, nodes))
	})

	It("keeps roles referenced as instance profile by a machine template that is not being deleted", func() {
		cp := "control-plane-" + cluster
		account.addRole(cp, ownedTags(cluster), daysAgo(400), daysAgo(200))
		template := &capa.AWSMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: cluster + "-control-plane", Namespace: namespace},
			Spec: capa.AWSMachineTemplateSpec{Template: capa.AWSMachineTemplateResource{
				Spec: capa.AWSMachineSpec{InstanceType: "m5.large", IAMInstanceProfile: cp},
			}},
		}
		Expect(k8sClient.Create(ctx, template)).To(Succeed())

		result, err := cleaner.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Kept).To(ConsistOf("123456789012/" + cp))
		Expect(account.roleNames()).To(ConsistOf(cp))
	})

	It("keeps the roles of clusters on releases older than v34 and deletes them on newer releases", func() {
		old := cluster + "old"
		createCluster(old, "33.1.0")
		createCluster(cluster, "35.2.2")
		account.addRole("control-plane-"+old, ownedTags(old), daysAgo(400), daysAgo(200))
		account.addRole("control-plane-"+cluster, ownedTags(cluster), daysAgo(400), daysAgo(200))

		result, err := cleaner.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Kept).To(ConsistOf("123456789012/control-plane-" + old))
		Expect(result.Deleted).To(ConsistOf("123456789012/control-plane-" + cluster))
		Expect(account.roleNames()).To(ConsistOf("control-plane-" + old))
	})

	It("ignores roles that are not legacy roles of this operator", func() {
		unowned := "control-plane-" + cluster + "x"
		crossplane := "nodes-pool1-" + cluster
		wrongCluster := "nodes-pool2-" + cluster
		newName := cluster + "-control-plane"
		account.addRole(unowned, []iamtypes.Tag{{Key: aws.String(controllers.ClusterTagPrefix + cluster + "x"), Value: aws.String("owned")}}, daysAgo(400), nil)
		account.addRole(crossplane, append(ownedTags(cluster), iamtypes.Tag{Key: aws.String("crossplane-kind"), Value: aws.String("role.iam.aws.upbound.io")}), daysAgo(400), nil)
		account.addRole(wrongCluster, ownedTags("someone-else"), daysAgo(400), nil)
		account.addRole(newName, ownedTags(cluster), daysAgo(400), nil)

		result, err := cleaner.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Deleted).To(BeEmpty())
		Expect(result.Kept).To(BeEmpty())
		Expect(account.roleNames()).To(ConsistOf(unowned, crossplane, wrongCluster, newName))
	})

	It("keeps instance profiles it did not create", func() {
		cp := "control-plane-" + cluster
		account.addRole(cp, ownedTags(cluster), daysAgo(400), daysAgo(200))
		account.instanceProfiles[cp] = []string{"shared-profile"}

		_, err := cleaner.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(account.roleNames()).To(BeEmpty())
		Expect(account.removedFromProfiles).To(ConsistOf("shared-profile/" + cp))
		Expect(account.deletedProfiles).To(BeEmpty())
	})
})

// fakeIAM is an in-memory IAM API for one account.
type fakeIAM struct {
	mu                  sync.Mutex
	roles               map[string]iamtypes.Role
	instanceProfiles    map[string][]string // role name -> instance profile names
	attached            map[string][]string // role name -> policy ARNs
	inline              map[string][]string // role name -> policy names
	deletedProfiles     []string
	removedFromProfiles []string
}

func newFakeIAM() *fakeIAM {
	return &fakeIAM{
		roles:            map[string]iamtypes.Role{},
		instanceProfiles: map[string][]string{},
		attached:         map[string][]string{},
		inline:           map[string][]string{},
	}
}

func (f *fakeIAM) addRole(name string, tags []iamtypes.Tag, created, lastUsed *time.Time) {
	role := iamtypes.Role{RoleName: aws.String(name), Tags: tags, CreateDate: created}
	if lastUsed != nil {
		role.RoleLastUsed = &iamtypes.RoleLastUsed{LastUsedDate: lastUsed}
	}
	f.roles[name] = role
}

func (f *fakeIAM) roleNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	names := make([]string, 0, len(f.roles))
	for n := range f.roles {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func noSuchEntity(name string) error {
	return &iamtypes.NoSuchEntityException{Message: aws.String(name + " not found")}
}

func (f *fakeIAM) ListRoles(_ context.Context, _ *iam.ListRolesInput, _ ...func(*iam.Options)) (*iam.ListRolesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &iam.ListRolesOutput{}
	for _, r := range f.roles {
		// Like the real API, ListRoles returns neither tags nor last usage.
		out.Roles = append(out.Roles, iamtypes.Role{RoleName: r.RoleName})
	}
	return out, nil
}

func (f *fakeIAM) GetRole(_ context.Context, in *iam.GetRoleInput, _ ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.roles[aws.ToString(in.RoleName)]
	if !ok {
		return nil, noSuchEntity(aws.ToString(in.RoleName))
	}
	return &iam.GetRoleOutput{Role: &r}, nil
}

func (f *fakeIAM) ListInstanceProfilesForRole(_ context.Context, in *iam.ListInstanceProfilesForRoleInput, _ ...func(*iam.Options)) (*iam.ListInstanceProfilesForRoleOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &iam.ListInstanceProfilesForRoleOutput{}
	for _, p := range f.instanceProfiles[aws.ToString(in.RoleName)] {
		out.InstanceProfiles = append(out.InstanceProfiles, iamtypes.InstanceProfile{InstanceProfileName: aws.String(p)})
	}
	return out, nil
}

func (f *fakeIAM) RemoveRoleFromInstanceProfile(_ context.Context, in *iam.RemoveRoleFromInstanceProfileInput, _ ...func(*iam.Options)) (*iam.RemoveRoleFromInstanceProfileOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	role, profile := aws.ToString(in.RoleName), aws.ToString(in.InstanceProfileName)
	var rest []string
	for _, p := range f.instanceProfiles[role] {
		if p != profile {
			rest = append(rest, p)
		}
	}
	f.instanceProfiles[role] = rest
	f.removedFromProfiles = append(f.removedFromProfiles, profile+"/"+role)
	return &iam.RemoveRoleFromInstanceProfileOutput{}, nil
}

func (f *fakeIAM) DeleteInstanceProfile(_ context.Context, in *iam.DeleteInstanceProfileInput, _ ...func(*iam.Options)) (*iam.DeleteInstanceProfileOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedProfiles = append(f.deletedProfiles, aws.ToString(in.InstanceProfileName))
	return &iam.DeleteInstanceProfileOutput{}, nil
}

func (f *fakeIAM) ListAttachedRolePolicies(_ context.Context, in *iam.ListAttachedRolePoliciesInput, _ ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &iam.ListAttachedRolePoliciesOutput{}
	for _, p := range f.attached[aws.ToString(in.RoleName)] {
		out.AttachedPolicies = append(out.AttachedPolicies, iamtypes.AttachedPolicy{PolicyArn: aws.String(p)})
	}
	return out, nil
}

func (f *fakeIAM) DetachRolePolicy(_ context.Context, in *iam.DetachRolePolicyInput, _ ...func(*iam.Options)) (*iam.DetachRolePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	role := aws.ToString(in.RoleName)
	var rest []string
	for _, p := range f.attached[role] {
		if p != aws.ToString(in.PolicyArn) {
			rest = append(rest, p)
		}
	}
	f.attached[role] = rest
	return &iam.DetachRolePolicyOutput{}, nil
}

func (f *fakeIAM) ListRolePolicies(_ context.Context, in *iam.ListRolePoliciesInput, _ ...func(*iam.Options)) (*iam.ListRolePoliciesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &iam.ListRolePoliciesOutput{PolicyNames: append([]string(nil), f.inline[aws.ToString(in.RoleName)]...)}, nil
}

func (f *fakeIAM) DeleteRolePolicy(_ context.Context, in *iam.DeleteRolePolicyInput, _ ...func(*iam.Options)) (*iam.DeleteRolePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	role := aws.ToString(in.RoleName)
	var rest []string
	for _, p := range f.inline[role] {
		if p != aws.ToString(in.PolicyName) {
			rest = append(rest, p)
		}
	}
	f.inline[role] = rest
	return &iam.DeleteRolePolicyOutput{}, nil
}

func (f *fakeIAM) DeleteRole(_ context.Context, in *iam.DeleteRoleInput, _ ...func(*iam.Options)) (*iam.DeleteRoleOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := aws.ToString(in.RoleName)
	if len(f.attached[name]) > 0 || len(f.inline[name]) > 0 || len(f.instanceProfiles[name]) > 0 {
		// Like the real API, refuse to delete a role that still has
		// policies or instance profiles.
		return nil, fmt.Errorf("DeleteConflict: role %s still has %s", name, strings.Join(append(append(f.attached[name], f.inline[name]...), f.instanceProfiles[name]...), ","))
	}
	if _, ok := f.roles[name]; !ok {
		return nil, noSuchEntity(name)
	}
	delete(f.roles, name)
	return &iam.DeleteRoleOutput{}, nil
}
