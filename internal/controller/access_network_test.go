/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"testing"

	lab "github.com/ictsc/ictsc-kocto/api/v1alpha1"
	"github.com/ictsc/ictsc-kocto/internal/accessnet"
	. "github.com/onsi/gomega"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	virtv1 "kubevirt.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func numbered(f *problemFixture) {
	f.problem.Spec.ProblemNumber = new(int32(10))
	f.problem.Spec.Access = []lab.AccessEndpoint{{Name: "A / B", Node: "r", Interface: "eth1"}}
	Expect(f.client.Update(ctx, f.problem)).To(Succeed())
}

func readNAD(cl client.Client, name string) *unstructured.Unstructured {
	n := &unstructured.Unstructured{}
	n.SetGroupVersionKind(nadGVK)
	Expect(cl.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, n)).To(Succeed())
	return n
}

func checkNAD(cl client.Client, name string, vlan int) {
	n := readNAD(cl, name)
	config, _, err := unstructured.NestedString(n.Object, "spec", "config")
	Expect(err).NotTo(HaveOccurred())
	Expect(config).To(MatchJSON(fmt.Sprintf(`{"cniVersion":"0.4.0","name":"%s","plugins":[{"type":"bridge","bridge":"br0","vlan":%d,"ipam":{"type":"static","addresses":[{"address":"192.168.10.1/24","gateway":"192.168.10.254"}],"routes":[{"dst":"0.0.0.0/0"}]}},{"type":"tuning","sysctl":{"net.ipv4.ip_forward":"0"}}]}`, name, vlan)))
}

func accessFixtureConfig(t *testing.T) accessnet.Config {
	RegisterTestingT(t)
	old := ctx
	ctx = t.Context()
	t.Cleanup(func() { ctx = old })
	cfg := accessnet.DefaultConfig()
	cfg.Bridge = "br0"
	return cfg
}

func TestAccessBundleRequired(t *testing.T) {
	cfg := accessFixtureConfig(t)
	f := newProblemFixture()
	numbered(f)
	f.boot()
	Expect(f.vm().Spec).To(Equal(problemVirtualMachine(f.problem).Spec))
	f.reconciler.Access = cfg
	f.reconcile()
	Expect(apiMeta.FindStatusCondition(f.problem.Status.Conditions, "VMReady").Reason).To(Equal("AccessBundleRequired"))

}

func TestAuthorAccess(t *testing.T) {
	cfg := accessFixtureConfig(t)
	f := newBundleFixture()
	numbered(f)
	f.reconciler.Access = cfg
	startBundle(f)
	finishBundle(f)
	vm := f.vm()
	s := vm.Spec.Template.Spec
	Expect(s.Domain.Devices.Interfaces).To(HaveLen(2))
	Expect(s.Domain.Devices.Interfaces[0].Bridge).NotTo(BeNil())
	Expect(s.Domain.Devices.Interfaces[0].ACPIIndex).To(Equal(101))
	Expect(s.Domain.Devices.Interfaces[1].Masquerade).NotTo(BeNil())
	Expect(s.Networks[1].Pod).NotTo(BeNil())
	Expect(s.DNSConfig.Nameservers).To(Equal([]string{"1.1.1.1"}))
	name := s.Networks[0].Multus.NetworkName
	checkNAD(f.client, name, 3010)
	n := readNAD(f.client, name)
	n.SetLabels(nil)
	n.Object["spec"] = map[string]any{"config": "bad"}
	Expect(f.client.Update(ctx, n)).To(Succeed())
	vm.Spec.Template.Spec.Networks = nil
	Expect(f.client.Update(ctx, vm)).To(Succeed())
	f.reconcile()
	checkNAD(f.client, name, 3010)
	n = readNAD(f.client, name)
	Expect(n.GetLabels()[problemUIDLabel]).To(Equal(string(f.problem.UID)))
	vm = f.vm()
	Expect(vm.Spec.Template.Spec.Networks).To(Equal(s.Networks))
	vm.Spec.Template.Spec.Domain.Devices.Interfaces[0].MacAddress = "02:00:00:00:00:01"
	Expect(f.client.Update(ctx, vm)).To(Succeed())
	f.reconcile()
	Expect(readNAD(f.client, name).GetResourceVersion()).To(Equal(n.GetResourceVersion()))
	f.problem.Spec.ProblemNumber = new(int32(11))
	Expect(f.client.Update(ctx, f.problem)).To(Succeed())
	f.reconcile()
	Expect(f.vm().ResourceVersion).To(Equal(vm.ResourceVersion))
	n = readNAD(f.client, name)
	Expect(n.GetLabels()[problemNumberLabel]).To(Equal("11"))
	Expect(n.Object["spec"]).To(HaveKeyWithValue("config", ContainSubstring(`"vlan":3011`)))
	n.SetOwnerReferences(nil)
	Expect(f.client.Update(ctx, n)).To(Succeed())
	f.reconcile()
	Expect(apiMeta.FindStatusCondition(f.problem.Status.Conditions, "VMReady").Reason).To(Equal("ResourceConflict"))
	n.SetLabels(map[string]string{problemUIDLabel: "other", problemNumberLabel: "11"})
	Expect(f.client.Update(ctx, n)).To(Succeed())
	f.reconcile()
	Expect(apiMeta.FindStatusCondition(f.problem.Status.Conditions, "VMReady").Reason).To(Equal("ProblemNumberConflict"))
	result, err := f.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.problem)})
	Expect(err).NotTo(HaveOccurred())
	Expect(result.RequeueAfter).To(BeNumerically(">", 0))
	Expect(f.vm().ResourceVersion).To(Equal(vm.ResourceVersion))

}

func TestInvalidTeamNumbers(t *testing.T) {
	cfg := accessFixtureConfig(t)
	for _, number := range []*int32{nil, new(int32(1)), new(int32(20)), new(int32(40))} {
		g := newChallengeFixture()
		numbered(g.problemFixture)
		g.reconciler.Access = cfg
		g.challenge.Spec.Teams[0].TeamNumber = new(int32(1))
		g.challenge.Spec.Teams[1].TeamNumber = number
		Expect(g.client.Update(ctx, g.challenge)).To(Succeed())

		g.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(g.challenge.Status.Conditions, "Ready").Reason).To(Equal("InvalidTeamNumbers"))
		Expect(g.client.Get(ctx, client.ObjectKeyFromObject(g.problem), g.problem)).To(Succeed())
		Expect(g.problem.Status.ActiveChallenge).To(BeNil())
	}
}

func TestTeamAccess(t *testing.T) {
	cfg := accessFixtureConfig(t)
	g := newChallengeFixture()
	numbered(g.problemFixture)
	g.reconciler.Access = cfg
	g.challenge.Spec.Teams[0].TeamNumber = new(int32(1))
	g.challenge.Spec.Teams[1].TeamNumber = new(int32(2))
	Expect(g.client.Update(ctx, g.challenge)).To(Succeed())
	g.enableBundle()
	author := g.vm()
	setAccessNICs(author, 1, cfg.AuthorNameservers, true)
	Expect(g.client.Update(ctx, author)).To(Succeed())
	g.reconciler.StartVM = func(c context.Context, v *virtv1.VirtualMachine) error {
		spec := v.Spec.Template.Spec
		Expect(spec.Networks).To(HaveLen(1))
		Expect(spec.Domain.Devices.Interfaces).To(HaveLen(1))
		Expect(spec.DNSConfig.Nameservers).To(Equal([]string{"192.168.10.254"}))
		Expect(spec.Networks[0].Multus.NetworkName).To(Equal(nadName(v.Name, 0)))
		return g.start(c, v)
	}
	g.bootTeams()
	_, teamVM, _ := challengeTeamNames(g.challenge, "a")
	checkNAD(g.client, nadName(teamVM, 0), 1110)
	Expect(apiMeta.IsStatusConditionTrue(g.challenge.Status.Teams[0].Conditions, "AccessAttached")).To(BeTrue())
	key := client.ObjectKey{Name: teamVM, Namespace: "default"}
	before := &virtv1.VirtualMachine{}
	Expect(g.client.Get(ctx, key, before)).To(Succeed())
	g.reconciler.Access.TeamNameservers = []string{"::1"}
	g.reconcileChallenge()
	g.reconciler.Access.Bridge = ""
	g.reconcileChallenge()
	after := &virtv1.VirtualMachine{}
	Expect(g.client.Get(ctx, key, after)).To(Succeed())
	Expect(after.Spec).To(Equal(before.Spec))
	Expect(apiMeta.IsStatusConditionTrue(g.challenge.Status.Teams[0].Conditions, "Ready")).To(BeTrue())

	g.reconciler.Access = cfg
	after.Spec.Template.Spec.Networks[0].Multus.NetworkName = nadName(author.Name, 0)
	Expect(g.client.Update(ctx, after)).To(Succeed())
	g.reconcileChallenge()
	Expect(apiMeta.FindStatusCondition(g.challenge.Status.Teams[0].Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
}

func TestAccessConfigChangesDuringChallenge(t *testing.T) {
	cfg := accessFixtureConfig(t)
	tooHigh, reserved := cfg, cfg
	tooHigh.VLANBase = 4090
	reserved.AuthorTeam = 1
	for name, tc := range map[string]struct {
		before, after accessnet.Config
		numbers       []*int32
	}{
		"invalid VLAN":          {cfg, tooHigh, []*int32{new(int32(1)), new(int32(2))}},
		"reserved team number":  {cfg, reserved, []*int32{new(int32(1)), new(int32(2))}},
		"enabled after locking": {accessnet.Config{}, cfg, []*int32{nil, nil}},
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			g := newChallengeFixture()
			numbered(g.problemFixture)
			g.reconciler.Access = tc.before
			for i, number := range tc.numbers {
				g.challenge.Spec.Teams[i].TeamNumber = number
			}
			Expect(g.client.Update(ctx, g.challenge)).To(Succeed())
			g.enableBundle()
			g.bootTeams()
			_, teamVM, _ := challengeTeamNames(g.challenge, "a")
			key := client.ObjectKey{Name: teamVM, Namespace: "default"}
			before, after := &virtv1.VirtualMachine{}, &virtv1.VirtualMachine{}
			Expect(g.client.Get(ctx, key, before)).To(Succeed())

			g.reconciler.Access = tc.after
			g.reconcileChallenge()
			Expect(g.client.Get(ctx, key, after)).To(Succeed())
			Expect(after.Spec).To(Equal(before.Spec))
			Expect(apiMeta.FindStatusCondition(g.challenge.Status.Conditions, "Ready").Reason).NotTo(Equal("InvalidTeamNumbers"))
			for _, team := range g.challenge.Status.Teams {
				Expect(apiMeta.IsStatusConditionTrue(team.Conditions, "Failed")).To(BeFalse())
				Expect(apiMeta.IsStatusConditionTrue(team.Conditions, "Ready")).To(BeTrue())
			}

			// 設定に誤りがあっても、ロック中の作問VMの処理は止めない。
			g.problemFixture.reconciler.Access = tooHigh
			g.reconcile()
			Expect(apiMeta.FindStatusCondition(g.problem.Status.Conditions, "VMReady").Reason).NotTo(Equal("InvalidAccessNetwork"))
		})
	}
}

func TestAccessNetworkDisabled(t *testing.T) {
	cfg := accessFixtureConfig(t)
	f := newBundleFixture()
	numbered(f)
	f.reconcile()
	Expect(apiMeta.FindStatusCondition(f.problem.Status.Conditions, "VMReady").Reason).To(Equal("AccessNetworkDisabled"))
	Expect(f.problem.Status.BundleRef).To(BeNil())
	f.reconciler.Access = cfg
	f.reconcile()
	Expect(f.problem.Status.BundleRef).NotTo(BeNil())
}

func TestProblemNumberOrder(t *testing.T) {
	cfg := accessFixtureConfig(t)
	f := newBundleFixture()
	numbered(f)
	other := f.problem.DeepCopy()
	other.Name, other.ResourceVersion = "other", ""
	Expect(f.client.Create(ctx, other)).To(Succeed()) // UIDは"created-1"になり、同時刻なら先とみなす。
	user := func(p *lab.Problem) string {
		user, err := problemNumberUser(ctx, f.client, p)
		Expect(err).NotTo(HaveOccurred())
		return user
	}
	Expect(user(f.problem)).To(Equal("Problem default/other"))
	Expect(user(other)).To(BeEmpty())

	// 先にNADを作ったProblemは、番号を使い続ける。
	owner := *metav1.NewControllerRef(f.problem, lab.GroupVersion.WithKind("Problem"))
	Expect(ensureNADs(ctx, f.client, f.client, cfg, nadTarget{f.problem, owner, map[string]string{}, "vm", 20})).To(Succeed())
	Expect(user(f.problem)).To(BeEmpty())
	Expect(user(other)).To(Equal("Problem default/author"))
	Expect(f.client.Delete(ctx, f.problem)).To(Succeed())
	Expect(user(other)).To(Equal("NetworkAttachmentDefinition default/vm-net-0"))
}

func TestDuplicateTeamsAfterEnabling(t *testing.T) {
	cfg := accessFixtureConfig(t)
	g := newChallengeFixture()
	numbered(g.problemFixture)
	for i := range g.challenge.Spec.Teams {
		g.challenge.Spec.Teams[i].TeamNumber = new(int32(1))
	}
	Expect(g.client.Update(ctx, g.challenge)).To(Succeed())
	g.enableBundle()
	g.reconcileChallenge()
	Expect(g.client.Get(ctx, client.ObjectKeyFromObject(g.problem), g.problem)).To(Succeed())
	Expect(g.problem.Status.ActiveChallenge).NotTo(BeNil())
	g.reconciler.Access = cfg
	g.bootTeams()
	for _, team := range g.challenge.Status.Teams {
		_, name, _ := challengeTeamNames(g.challenge, team.ID)
		vm := &virtv1.VirtualMachine{}
		Expect(g.client.Get(ctx, client.ObjectKey{Name: name, Namespace: "default"}, vm)).To(Succeed())
		Expect(vm.Spec.Template.Spec.Networks).To(BeEmpty())
		Expect(apiMeta.IsStatusConditionTrue(team.Conditions, "Ready")).To(BeTrue())
		Expect(apiMeta.FindStatusCondition(team.Conditions, "AccessAttached").Reason).To(Equal("TeamNumberConflict"))
	}
}

func TestInvalidTeamDoesNotBlockOthers(t *testing.T) {
	cfg := accessFixtureConfig(t)
	g := newChallengeFixture()
	numbered(g.problemFixture)
	g.reconciler.Access = cfg
	g.challenge.Spec.Teams[0].TeamNumber = new(int32(30))
	g.challenge.Spec.Teams[1].TeamNumber = new(int32(1))
	Expect(g.client.Update(ctx, g.challenge)).To(Succeed())
	g.enableBundle()
	g.reconcileChallenge()
	g.reconciler.Access.VLANBase = 2000
	g.bootTeams()

	first, second := g.challenge.Status.Teams[0], g.challenge.Status.Teams[1]
	Expect(apiMeta.FindStatusCondition(first.Conditions, "Ready").Reason).To(Equal("InvalidAccessNetwork"))
	Expect(apiMeta.IsStatusConditionTrue(first.Conditions, "Failed")).To(BeFalse())
	Expect(apiMeta.IsStatusConditionTrue(second.Conditions, "Ready")).To(BeTrue())

	g.reconciler.Access = cfg
	g.reconcileChallenge()
	g.reconcileChallenge()
	first = g.challenge.Status.Teams[0]
	Expect(apiMeta.IsStatusConditionTrue(first.Conditions, "Ready")).To(BeTrue())
	Expect(apiMeta.IsStatusConditionTrue(first.Conditions, "AccessAttached")).To(BeTrue())
	_, name, _ := challengeTeamNames(g.challenge, first.ID)
	checkNAD(g.client, nadName(name, 0), 4010)
}
