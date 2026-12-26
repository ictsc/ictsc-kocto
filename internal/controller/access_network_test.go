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
	"fmt"
	"testing"

	lab "github.com/ictsc/ictsc-kocto/api/v1alpha1"
	"github.com/ictsc/ictsc-kocto/internal/accessnet"
	. "github.com/onsi/gomega"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
