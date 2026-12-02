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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	capa "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capi "sigs.k8s.io/cluster-api/api/v1beta1"

	"github.com/giantswarm/capa-iam-operator/v3/controllers"
)

var _ = Describe("RoleCleaner", func() {
	const (
		accountID      = "123456789012"
		otherAccountID = "210987654321"
	)

	var (
		ctx       context.Context
		namespace string
		now       time.Time
		// cluster is the name of a cluster whose roles are in the fake
		// account. It is unique per spec, because envtest objects of other
		// specs are visible to the cleaner too.
		cluster  string
		roleARN  string
		account  *fakeIAM
		accounts map[string]*fakeIAM
		cleaner  *controllers.RoleCleaner
	)

	SetupNamespaceBeforeAfterEach(&namespace)

	BeforeEach(func() {
		ctx = context.Background()
		now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		cluster = "c" + uuid.NewString()[:8]
		roleARN = fmt.Sprintf("arn:aws:iam::%s:role/%s-identity", accountID, cluster)
		account = newFakeIAM()
		accounts = map[string]*fakeIAM{roleARN: account}

		cleaner = &controllers.RoleCleaner{
			Reader: k8sClient,
			IAMClientFactory: func(_ context.Context, arn, _ string) (controllers.IAMAPI, error) {
				if a, ok := accounts[arn]; ok {
					return a, nil
				}
				// Accounts of other specs' objects: empty.
				return newFakeIAM(), nil
			},
			Mode:         controllers.RoleCleanupDelete,
			MinUnusedAge: 30 * 24 * time.Hour,
			Now:          func() time.Time { return now },
		}

		// An AWSCluster using the account, so the cleaner looks into it. The
		// Cluster objects are created by the specs that need them.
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

	// addUnusedRole adds a role owned by the operator for clusterName that
	// was last used 200 days ago.
	addUnusedRole := func(name, clusterName string) {
		account.addRole(name, ownedTags(clusterName), daysAgo(400), daysAgo(200))
	}

	id := func(role string) string { return accountID + "/" + role }

	createCluster := func(name, release string) {
		c := &capi.Cluster{ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{"release.giantswarm.io/version": release},
		}}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
	}

	// createCrossplaneRole creates a Crossplane-managed role with the given
	// AWS name.
	createCrossplaneRole := func(awsName string, ready bool) {
		readyStatus := "False"
		if ready {
			readyStatus = "True"
		}
		condition := func(conditionType, conditionStatus string) map[string]any {
			return map[string]any{"type": conditionType, "status": conditionStatus}
		}
		role := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "iam.aws.upbound.io/v1beta1",
			"kind":       "Role",
			"metadata": map[string]any{
				"name":        "xp-" + strings.ToLower(awsName),
				"annotations": map[string]any{"crossplane.io/external-name": awsName},
			},
			"status": map[string]any{"conditions": []any{
				condition("Synced", "True"),
				condition("Ready", readyStatus),
			}},
		}}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(context.Background(), role)).To(Succeed()) })
	}

	Context("for a cluster that no longer exists", func() {
		It("deletes all roles the operator created, with their instance profiles and policies", func() {
			cp := "control-plane-" + cluster
			nodes := "nodes-pool0-" + cluster
			bastion := "bastion-" + cluster
			irsa := []string{
				cluster + "-Route53Manager-Role",
				cluster + "-irsa-role",
				cluster + "-CertManager-Role",
				cluster + "-ALBController-Role",
				cluster + "-ebs-csi-driver-role",
				cluster + "-efs-csi-driver-role",
				cluster + "-cluster-autoscaler-role",
			}
			addUnusedRole(cp, cluster)
			account.addRole(nodes, ownedTags(cluster), daysAgo(400), nil)
			addUnusedRole(bastion, cluster)
			for _, r := range irsa {
				addUnusedRole(r, cluster)
				account.inline[r] = []string{r + "-policy"}
			}
			account.instanceProfiles[cp] = []string{cp}
			account.instanceProfiles[nodes] = []string{nodes}
			account.attached[cp] = []string{"arn:aws:iam::aws:policy/Managed"}
			account.inline[nodes] = []string{"nodes-policy"}

			result, err := cleaner.Run(ctx)
			Expect(err).NotTo(HaveOccurred())
			expected := []string{id(cp), id(nodes), id(bastion)}
			for _, r := range irsa {
				expected = append(expected, id(r))
			}
			Expect(result.Deleted).To(ConsistOf(expected))
			Expect(result.Kept).To(BeEmpty())
			Expect(account.roleNames()).To(BeEmpty())
			Expect(account.deletedProfiles).To(ConsistOf(cp, nodes))
		})

		It("only reports the roles in dry-run mode", func() {
			cp := "control-plane-" + cluster
			certManager := cluster + "-CertManager-Role"
			addUnusedRole(cp, cluster)
			addUnusedRole(certManager, cluster)
			cleaner.Mode = controllers.RoleCleanupDryRun

			result, err := cleaner.Run(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Deleted).To(ConsistOf(id(cp), id(certManager)))
			Expect(account.roleNames()).To(ConsistOf(cp, certManager))
		})

		It("keeps roles that were used recently", func() {
			cp := "control-plane-" + cluster
			account.addRole(cp, ownedTags(cluster), daysAgo(400), daysAgo(3))
			certManager := cluster + "-CertManager-Role"
			// Never used, but created recently.
			account.addRole(certManager, ownedTags(cluster), daysAgo(5), nil)

			result, err := cleaner.Run(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Deleted).To(BeEmpty())
			Expect(result.Kept).To(ConsistOf(id(cp), id(certManager)))
			Expect(account.roleNames()).To(ConsistOf(cp, certManager))
		})

		It("keeps roles referenced as instance profile by a machine template that is not being deleted", func() {
			cp := "control-plane-" + cluster
			addUnusedRole(cp, cluster)
			template := &capa.AWSMachineTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: cluster + "-control-plane", Namespace: namespace},
				Spec: capa.AWSMachineTemplateSpec{Template: capa.AWSMachineTemplateResource{
					Spec: capa.AWSMachineSpec{InstanceType: "m5.large", IAMInstanceProfile: cp},
				}},
			}
			Expect(k8sClient.Create(ctx, template)).To(Succeed())

			result, err := cleaner.Run(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Kept).To(ConsistOf(id(cp)))
			Expect(account.roleNames()).To(ConsistOf(cp))
		})

		It("keeps instance profiles it did not create", func() {
			cp := "control-plane-" + cluster
			addUnusedRole(cp, cluster)
			account.instanceProfiles[cp] = []string{"shared-profile"}

			_, err := cleaner.Run(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(account.roleNames()).To(BeEmpty())
			Expect(account.removedFromProfiles).To(ConsistOf("shared-profile/" + cp))
			Expect(account.deletedProfiles).To(BeEmpty())
		})
	})

	Context("for a cluster that still exists", func() {
		It("keeps node roles until the cluster is on v34 and app roles until it is on v35", func() {
			v33, v34 := cluster+"a", cluster+"b"
			createCluster(v33, "33.1.0")
			createCluster(v34, "34.5.1")
			for _, c := range []string{v33, v34} {
				createCrossplaneRole(c+"-control-plane", true)
				addUnusedRole("control-plane-"+c, c)
				addUnusedRole(c+"-CertManager-Role", c)
			}

			result, err := cleaner.Run(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Deleted).To(ConsistOf(id("control-plane-" + v34)))
			Expect(result.Kept).To(ConsistOf(id("control-plane-"+v33), id(v33+"-CertManager-Role"), id(v34+"-CertManager-Role")))
		})

		It("only deletes node roles once the Crossplane replacement exists and is Ready", func() {
			createCluster(cluster, "36.2.0")
			cp := "control-plane-" + cluster
			nodes := "nodes-pool0-" + cluster
			addUnusedRole(cp, cluster)
			addUnusedRole(nodes, cluster)
			createCrossplaneRole(cluster+"-control-plane", true)
			createCrossplaneRole(cluster+"-worker", false)

			result, err := cleaner.Run(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Deleted).To(ConsistOf(id(cp)))
			Expect(result.Kept).To(ConsistOf(id(nodes)))
		})

		It("keeps node roles when the replacement does not exist", func() {
			createCluster(cluster, "36.2.0")
			nodes := "nodes-pool0-" + cluster
			addUnusedRole(nodes, cluster)

			result, err := cleaner.Run(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Kept).To(ConsistOf(id(nodes)))
			Expect(account.roleNames()).To(ConsistOf(nodes))
		})

		It("deletes app roles without a replacement, but keeps them while the replacement is not Ready", func() {
			createCluster(cluster, "36.2.0")
			efs := cluster + "-efs-csi-driver-role"
			certManager := cluster + "-CertManager-Role"
			externalDNS := cluster + "-Route53Manager-Role"
			addUnusedRole(efs, cluster)
			addUnusedRole(certManager, cluster)
			addUnusedRole(externalDNS, cluster)
			// No EFS replacement: the app is not installed.
			createCrossplaneRole(cluster+"-cert-manager", false)
			createCrossplaneRole(cluster+"-external-dns", true)

			result, err := cleaner.Run(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Deleted).To(ConsistOf(id(efs), id(externalDNS)))
			Expect(result.Kept).To(ConsistOf(id(certManager)))
			Expect(account.roleNames()).To(ConsistOf(certManager))
		})
	})

	Context("for an account no cluster uses any more", func() {
		var (
			unusedARN     string
			unusedAccount *fakeIAM
		)

		BeforeEach(func() {
			unusedARN = fmt.Sprintf("arn:aws:iam::%s:role/%s-unused", otherAccountID, cluster)
			unusedAccount = newFakeIAM()
			accounts[unusedARN] = unusedAccount
			identity := &capa.AWSClusterRoleIdentity{
				ObjectMeta: metav1.ObjectMeta{Name: cluster + "-unused"},
				Spec: capa.AWSClusterRoleIdentitySpec{
					AWSRoleSpec: capa.AWSRoleSpec{RoleArn: unusedARN},
					SourceIdentityRef: &capa.AWSIdentityReference{
						Kind: capa.ControllerIdentityKind,
						Name: "default",
					},
				},
			}
			Expect(k8sClient.Create(ctx, identity)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(context.Background(), identity)).To(Succeed()) })
		})

		It("deletes the roles of deleted clusters there too", func() {
			cp := "control-plane-" + cluster
			unusedAccount.addRole(cp, ownedTags(cluster), daysAgo(400), daysAgo(200))

			result, err := cleaner.Run(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Deleted).To(ConsistOf(otherAccountID + "/" + cp))
			Expect(unusedAccount.roleNames()).To(BeEmpty())
		})

		It("skips the account without failing when it cannot be accessed", func() {
			unusedAccount.listErr = fmt.Errorf("AccessDenied")
			cp := "control-plane-" + cluster
			addUnusedRole(cp, cluster)

			result, err := cleaner.Run(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Deleted).To(ConsistOf(id(cp)))
		})
	})

	It("keeps the roles of a cluster that is not on this management cluster when its Crossplane roles exist in the account", func() {
		// The account is shared with another management cluster that runs
		// the cluster.
		cp := "control-plane-" + cluster
		certManager := cluster + "-CertManager-Role"
		addUnusedRole(cp, cluster)
		addUnusedRole(certManager, cluster)
		account.addRole(cluster+"-control-plane", nil, daysAgo(100), daysAgo(1))

		result, err := cleaner.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Deleted).To(BeEmpty())
		Expect(result.Kept).To(ConsistOf(id(cp), id(certManager)))
	})

	It("ignores roles that were not created by this operator", func() {
		unowned := "control-plane-" + cluster + "x"
		crossplane := "nodes-pool1-" + cluster
		wrongCluster := "nodes-pool2-" + cluster
		newName := cluster + "-control-plane"
		otherApp := cluster + "-cert-manager"
		account.addRole(unowned, []iamtypes.Tag{{Key: aws.String(controllers.ClusterTagPrefix + cluster + "x"), Value: aws.String("owned")}}, daysAgo(400), nil)
		account.addRole(crossplane, append(ownedTags(cluster), iamtypes.Tag{Key: aws.String("crossplane-kind"), Value: aws.String("role.iam.aws.upbound.io")}), daysAgo(400), nil)
		account.addRole(wrongCluster, ownedTags("someone-else"), daysAgo(400), nil)
		account.addRole(newName, ownedTags(cluster), daysAgo(400), nil)
		account.addRole(otherApp, ownedTags(cluster), daysAgo(400), nil)

		result, err := cleaner.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Deleted).To(BeEmpty())
		Expect(result.Kept).To(BeEmpty())
		Expect(account.roleNames()).To(ConsistOf(unowned, crossplane, wrongCluster, newName, otherApp))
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
	// listErr, if set, is returned by ListRoles.
	listErr error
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
	if f.listErr != nil {
		return nil, f.listErr
	}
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
