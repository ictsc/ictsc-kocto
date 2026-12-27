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
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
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
	Expect(config).To(MatchJSON(fmt.Sprintf(`{"cniVersion":"0.4.0","name":"%s","plugins":[{"type":"bridge","bridge":"br0","vlan":%d,"preserveDefaultVlan":false,"ipam":{"type":"static","addresses":[{"address":"192.168.10.1/24","gateway":"192.168.10.254"}],"routes":[{"dst":"0.0.0.0/0"}]}},{"type":"tuning","sysctl":{"net.ipv4.ip_forward":"0"}}]}`, name, vlan)))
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

func TestNumberedProblemWaitsForFlags(t *testing.T) {
	cfg := accessFixtureConfig(t)
	f := newBundleFixture()
	numbered(f)
	builder := f.reconciler.BundleBuilderImage
	f.reconciler.BundleBuilderImage = ""
	expectWaiting := func(reason string) {
		f.reconcile()
		f.reconcile()
		Expect(apiMeta.FindStatusCondition(f.problem.Status.Conditions, "VMReady").Reason).To(Equal(reason))
		disks := &cdiv1.DataVolumeList{}
		Expect(f.client.List(ctx, disks)).To(Succeed())
		Expect(disks.Items).To(BeEmpty())
	}
	expectWaiting("AccessNetworkDisabled")
	f.reconciler.Access = cfg
	expectWaiting("AccessBundleRequired")
	f.reconciler.BundleBuilderImage = builder
	startBundle(f)
	f.reconciler.Access = accessnet.Config{}
	expectWaiting("AccessNetworkDisabled")
	f.reconciler.Access = cfg
	finishBundle(f)
	vm := f.vm()
	Expect(vm.Spec.Template.Spec.Networks).To(HaveLen(2))
	f.reconciler.Access = accessnet.Config{}
	f.reconcile()
	Expect(apiMeta.FindStatusCondition(f.problem.Status.Conditions, "VMReady").Reason).To(Equal("AccessNetworkDisabled"))
	Expect(f.vm().ResourceVersion).To(Equal(vm.ResourceVersion))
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
	Expect(s.Domain.Devices.Interfaces[0].MacAddress).To(Equal("02:00:00:00:00:01"))
	Expect(s.Domain.Devices.Interfaces[1].Masquerade).NotTo(BeNil())
	Expect(s.Networks[1].Pod).NotTo(BeNil())
	Expect(s.DNSConfig.Nameservers).To(Equal([]string{"1.1.1.1"}))
	name := s.Networks[0].Multus.NetworkName
	checkNAD(f.client, name, 3010)
	n := readNAD(f.client, name)
	n.SetLabels(nil)
	Expect(f.client.Update(ctx, n)).To(Succeed())
	vm.Spec.Template.Spec.Networks = nil
	Expect(f.client.Update(ctx, vm)).To(Succeed())
	f.reconcile()
	checkNAD(f.client, name, 3010)
	n = readNAD(f.client, name)
	Expect(n.GetLabels()[problemUIDLabel]).To(Equal(string(f.problem.UID)))
	vm = f.vm()
	Expect(vm.Spec.Template.Spec.Networks).To(Equal(s.Networks))
	// KubeVirtが補うMACアドレスは差分とみなさない。
	vm.Spec.Template.Spec.Domain.Devices.Interfaces[1].MacAddress = "02:aa:00:00:00:01"
	Expect(f.client.Update(ctx, vm)).To(Succeed())
	f.reconcile()
	Expect(readNAD(f.client, name).GetResourceVersion()).To(Equal(n.GetResourceVersion()))
	Expect(f.vm().ResourceVersion).To(Equal(vm.ResourceVersion))
	n.SetOwnerReferences(nil)
	Expect(f.client.Update(ctx, n)).To(Succeed())
	f.reconcile()
	Expect(apiMeta.FindStatusCondition(f.problem.Status.Conditions, "VMReady").Reason).To(Equal("AccessNetworkConflict"))
	Expect(apiMeta.IsStatusConditionTrue(f.problem.Status.Conditions, "BundleReady")).To(BeTrue())
	n.SetLabels(map[string]string{problemUIDLabel: "other", problemNumberLabel: "10"})
	Expect(f.client.Update(ctx, n)).To(Succeed())
	f.reconcile()
	Expect(apiMeta.FindStatusCondition(f.problem.Status.Conditions, "VMReady").Reason).To(Equal("ProblemNumberConflict"))
	result, err := f.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.problem)})
	Expect(err).NotTo(HaveOccurred())
	Expect(result.RequeueAfter).To(BeNumerically(">", 0))
	Expect(f.vm().ResourceVersion).To(Equal(vm.ResourceVersion))

}

func TestAuthorAccessChangesAfterStop(t *testing.T) {
	cfg := accessFixtureConfig(t)
	shifted := cfg
	shifted.VLANBase = 1100
	for name, tc := range map[string]struct {
		number int32
		config accessnet.Config
		label  string
		vlan   int
	}{
		"problemNumber": {11, cfg, "11", 3011},
		"flag":          {10, shifted, "10", 3110},
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			f := newBundleFixture()
			numbered(f)
			f.reconciler.Access = cfg
			startBundle(f)
			finishBundle(f)
			nad := nadName(f.vm().Name, 0)
			other := f.problem.DeepCopy()
			other.Name, other.ResourceVersion = "other", ""
			Expect(f.client.Create(ctx, other)).To(Succeed())

			f.problem.Spec.ProblemNumber = new(tc.number)
			Expect(f.client.Update(ctx, f.problem)).To(Succeed())
			f.reconciler.Access = tc.config
			// KubeVirtが起動を記録するまで、切り替えを始めない。
			f.reconcile()
			Expect(*f.vm().Spec.RunStrategy).To(Equal(virtv1.RunStrategyAlways))
			checkNAD(f.client, nad, 3010)
			started := f.vm()
			started.Status.RunStrategy = virtv1.RunStrategyAlways
			Expect(f.client.Status().Update(ctx, started)).To(Succeed())
			// VMIがまだなくても、停止を指示するまでNADを変えない。
			f.reconcile()
			Expect(*f.vm().Spec.RunStrategy).To(Equal(virtv1.RunStrategyHalted))
			checkNAD(f.client, nad, 3010)

			vmi, pod := f.instanceAndPod()
			vm := f.vm()
			vm.Status.RunStrategy = virtv1.RunStrategyAlways
			Expect(f.client.Status().Update(ctx, vm)).To(Succeed())
			expectWaiting := func() {
				f.reconcile()
				Expect(apiMeta.FindStatusCondition(f.problem.Status.Conditions, "VMReady").Reason).To(Equal("VMReconfiguring"))
				Expect(*f.vm().Spec.RunStrategy).To(Equal(virtv1.RunStrategyHalted))
				checkNAD(f.client, nad, 3010)
				user, err := problemNumberUser(ctx, f.client, other)
				Expect(err).NotTo(HaveOccurred())
				Expect(user).To(Equal("Problem default/author"))
			}
			expectWaiting()
			Expect(f.client.Delete(ctx, vmi)).To(Succeed())
			expectWaiting()
			Expect(f.client.Delete(ctx, pod)).To(Succeed())
			expectWaiting()
			// VMIがない間、KubeVirtはObservedGenerationを更新しない。
			vm = f.vm()
			vm.Generation = 5
			Expect(f.client.Update(ctx, vm)).To(Succeed())
			vm.Status.ObservedGeneration = 4
			vm.Status.RunStrategy = virtv1.RunStrategyHalted
			Expect(f.client.Status().Update(ctx, vm)).To(Succeed())
			f.reconcile()
			n := readNAD(f.client, nad)
			Expect(n.GetLabels()[problemNumberLabel]).To(Equal(tc.label))
			Expect(n.Object["spec"]).To(HaveKeyWithValue("config", ContainSubstring(fmt.Sprintf(`"vlan":%d}`, tc.vlan))))
			Expect(*f.vm().Spec.RunStrategy).To(Equal(virtv1.RunStrategyAlways))
		})
	}
}

func TestAuthorResumesWhenNumberIsLost(t *testing.T) {
	cfg := accessFixtureConfig(t)
	for name, tc := range map[string]struct {
		number int32
		reason string
	}{"taken": {11, "ProblemNumberConflict"}, "invalid": {150, "InvalidAccessNetwork"}} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			f := newBundleFixture()
			numbered(f)
			f.reconciler.Access = cfg
			startBundle(f)
			finishBundle(f)
			vm := f.vm()
			vm.Status.RunStrategy = virtv1.RunStrategyAlways
			Expect(f.client.Status().Update(ctx, vm)).To(Succeed())
			f.problem.Spec.ProblemNumber = new(int32(11))
			Expect(f.client.Update(ctx, f.problem)).To(Succeed())
			f.reconcile()
			Expect(*f.vm().Spec.RunStrategy).To(Equal(virtv1.RunStrategyHalted))

			// 停止を待つ間に、先に作られたProblemが同じ番号に変わる。
			other := f.problem.DeepCopy()
			other.Name, other.ResourceVersion = "other", ""
			Expect(f.client.Create(ctx, other)).To(Succeed())
			f.problem.Spec.ProblemNumber = new(tc.number)
			Expect(f.client.Update(ctx, f.problem)).To(Succeed())
			f.reconcile()
			Expect(apiMeta.FindStatusCondition(f.problem.Status.Conditions, "VMReady").Reason).To(Equal(tc.reason))
			Expect(*f.vm().Spec.RunStrategy).To(Equal(virtv1.RunStrategyAlways))
			checkNAD(f.client, nadName(vm.Name, 0), 3010)
		})
	}
}

func TestLockLostBeforeAccessChecks(t *testing.T) {
	cfg := accessFixtureConfig(t)
	reserved := cfg
	reserved.AuthorTeam = 1
	for name, after := range map[string]accessnet.Config{"disabled": {}, "invalid teams": reserved} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			g := newChallengeFixture()
			numbered(g.problemFixture)
			g.reconciler.Access = cfg
			g.challenge.Spec.Teams[0].TeamNumber = new(int32(1))
			g.challenge.Spec.Teams[1].TeamNumber = new(int32(2))
			Expect(g.client.Update(ctx, g.challenge)).To(Succeed())
			g.enableBundle()
			g.bootTeams()
			Expect(apiMeta.IsStatusConditionTrue(g.challenge.Status.Conditions, "Accepted")).To(BeTrue())

			Expect(g.client.Get(ctx, client.ObjectKeyFromObject(g.problem), g.problem)).To(Succeed())
			g.problem.Status.ActiveChallenge = nil
			Expect(g.client.Status().Update(ctx, g.problem)).To(Succeed())
			g.reconciler.Access = after
			g.reconcileChallenge()
			failed := apiMeta.FindStatusCondition(g.challenge.Status.Conditions, "Failed")
			Expect(failed).NotTo(BeNil())
			Expect(failed.Reason).To(Equal("LockLost"))
		})
	}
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
		Expect(apiMeta.FindStatusCondition(g.challenge.Status.Conditions, "Accepted").Reason).To(Equal("InvalidTeamNumbers"))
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
	key := client.ObjectKey{Name: teamVM, Namespace: "default"}
	vm := &virtv1.VirtualMachine{}
	Expect(g.client.Get(ctx, key, vm)).To(Succeed())
	vm.Spec.Template.Spec.Networks[0].Multus.NetworkName = nadName(author.Name, 0)
	Expect(g.client.Update(ctx, vm)).To(Succeed())
	g.reconcileChallenge()
	Expect(apiMeta.FindStatusCondition(g.challenge.Status.Teams[0].Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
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

// チームaは起動済み、チームbは起動前の状態で設定を変える。
func TestAccessNetworkFixedDuringChallenge(t *testing.T) {
	cfg := accessFixtureConfig(t)
	shifted := cfg
	shifted.VLANBase = 1100
	shifted.TeamNameservers = []string{"192.0.2.1"}
	Expect(shifted.Validate()).To(Succeed())
	for name, after := range map[string]accessnet.Config{"shifted": shifted, "disabled": {}} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			g := newChallengeFixture()
			numbered(g.problemFixture)
			g.reconciler.Access = cfg
			g.challenge.Spec.Teams[0].TeamNumber = new(int32(1))
			g.challenge.Spec.Teams[1].TeamNumber = new(int32(2))
			Expect(g.client.Update(ctx, g.challenge)).To(Succeed())
			g.enableBundle()
			g.quiesce()
			g.finishSnapshot()
			g.finishClone("a")
			g.reconcileChallenge()
			g.reconcileChallenge()
			Expect(apiMeta.IsStatusConditionTrue(g.challenge.Status.Teams[0].Conditions, "Ready")).To(BeTrue())
			Expect(apiMeta.IsStatusConditionTrue(g.challenge.Status.Teams[1].Conditions, "Started")).To(BeFalse())

			g.reconciler.Access = after
			g.finishClone("b")
			g.reconcileChallenge()
			g.reconcileChallenge()
			Expect(apiMeta.IsStatusConditionTrue(g.challenge.Status.Conditions, "Ready")).To(BeTrue())
			for id, vlan := range map[string]int{"a": 1110, "b": 1210} {
				_, vmName, _ := challengeTeamNames(g.challenge, id)
				checkNAD(g.client, nadName(vmName, 0), vlan)
				vm := &virtv1.VirtualMachine{}
				Expect(g.client.Get(ctx, client.ObjectKey{Name: vmName, Namespace: "default"}, vm)).To(Succeed())
				Expect(vm.Spec.Template.Spec.DNSConfig.Nameservers).To(Equal([]string{"192.168.10.254"}))
			}
		})
	}
}

func TestChallengeWaitsForAccessNetwork(t *testing.T) {
	cfg := accessFixtureConfig(t)
	g := newChallengeFixture()
	numbered(g.problemFixture)
	g.challenge.Spec.Teams[0].TeamNumber = new(int32(1))
	g.challenge.Spec.Teams[1].TeamNumber = new(int32(2))
	Expect(g.client.Update(ctx, g.challenge)).To(Succeed())
	g.enableBundle()
	g.reconcileChallenge()
	Expect(apiMeta.FindStatusCondition(g.challenge.Status.Conditions, "Accepted").Reason).To(Equal("AccessNetworkDisabled"))
	Expect(g.client.Get(ctx, client.ObjectKeyFromObject(g.problem), g.problem)).To(Succeed())
	Expect(g.problem.Status.ActiveChallenge).To(BeNil())
	g.reconciler.Access = cfg
	g.bootTeams()
	Expect(g.challenge.Status.AccessNetwork.VLANBase).To(Equal(int32(1000)))
	Expect(apiMeta.IsStatusConditionTrue(g.challenge.Status.Conditions, "Ready")).To(BeTrue())
}
