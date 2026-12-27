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
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	virtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lab "github.com/ictsc/ictsc-kocto/api/v1alpha1"
	"github.com/ictsc/ictsc-kocto/internal/accessnet"
)

const problemNumberLabel = "lab.icttoracon.net/problem-number"

var nadGVK = schema.GroupVersionKind{Group: "k8s.cni.cncf.io", Version: "v1", Kind: "NetworkAttachmentDefinition"}

func nadName(vm string, i int) string { return fmt.Sprintf("%s-net-%d", vm, i) }

func nadConfig(name, bridge string, a accessnet.Attachment) string {
	data, _ := json.Marshal(map[string]any{
		"cniVersion": "0.4.0", "name": name, "plugins": []any{
			// 既定値はCNI pluginsのバージョンで違い、trueだとVLAN 1が他チームに届く。
			map[string]any{"type": "bridge", "bridge": bridge, "vlan": a.VLAN, "preserveDefaultVlan": false, "ipam": map[string]any{
				"type": "static", "addresses": []any{map[string]string{"address": a.Address.String(), "gateway": a.Gateway.String()}},
				"routes": []any{map[string]string{"dst": "0.0.0.0/0"}}}},
			map[string]any{"type": "tuning", "sysctl": map[string]string{"net.ipv4.ip_forward": "0"}},
		}})
	return string(data)
}

// problemNumberUserは、同じ番号を先に使っているProblemを返す。なければ空文字を返す。
func problemNumberUser(ctx context.Context, reader client.Reader, p *lab.Problem) (string, error) {
	problems := &lab.ProblemList{}
	if err := reader.List(ctx, problems); err != nil {
		return "", err
	}
	nads := &unstructured.UnstructuredList{}
	nads.SetGroupVersionKind(nadGVK.GroupVersion().WithKind(nadGVK.Kind + "List"))
	if err := reader.List(ctx, nads, client.MatchingLabels{problemNumberLabel: strconv.Itoa(int(*p.Spec.ProblemNumber))}); err != nil {
		return "", err
	}
	owned := false
	for _, nad := range nads.Items {
		if metav1.IsControlledBy(&nad, p) {
			owned = true
			continue
		}
		uid := nad.GetLabels()[problemUIDLabel]
		if uid == "" || uid == string(p.UID) {
			continue
		}
		for i := range problems.Items {
			if string(problems.Items[i].UID) == uid {
				return "Problem " + client.ObjectKeyFromObject(&problems.Items[i]).String(), nil
			}
		}
		return "NetworkAttachmentDefinition " + client.ObjectKeyFromObject(&nad).String(), nil
	}
	if owned {
		return "", nil
	}
	// NADができる前の重複は、先に作られたProblemを優先して防ぐ。
	for i := range problems.Items {
		o := &problems.Items[i]
		if o.UID != p.UID && o.Spec.ProblemNumber != nil && *o.Spec.ProblemNumber == *p.Spec.ProblemNumber && createdBefore(o, p) {
			return "Problem " + client.ObjectKeyFromObject(o).String(), nil
		}
	}
	return "", nil
}

func createdBefore(a, b *lab.Problem) bool {
	if a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.UID < b.UID
	}
	return a.CreationTimestamp.Before(&b.CreationTimestamp)
}

// nadTargetは、NADを使うVMとその持ち主を表す。
type nadTarget struct {
	problem *lab.Problem
	owner   metav1.OwnerReference
	labels  map[string]string
	vmName  string
	team    int
}

// nadChangeは、作成か更新が要るNADを表す。
type nadChange struct {
	obj    *unstructured.Unstructured
	create bool
	// reconfigureは、既存の設定が変わり、使用中のVMには再起動するまで反映されないことを示す。
	reconfigure bool
}

func ensureNADs(ctx context.Context, reader client.Reader, w client.Writer, c accessnet.Config, target nadTarget) error {
	changes, err := planNADs(ctx, reader, c, target)
	if err != nil {
		return err
	}
	return applyNADs(ctx, w, changes)
}

func applyNADs(ctx context.Context, w client.Writer, changes []nadChange) error {
	for _, change := range changes {
		var err error
		if change.create {
			err = w.Create(ctx, change.obj)
		} else {
			err = w.Update(ctx, change.obj)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// planNADsは、書き込みをせずに必要な変更だけを返す。
func planNADs(ctx context.Context, reader client.Reader, c accessnet.Config, target nadTarget) ([]nadChange, error) {
	var changes []nadChange
	p, owner, labels := target.problem, target.owner, target.labels
	number := int(*p.Spec.ProblemNumber)
	labels[problemNumberLabel] = strconv.Itoa(number)
	labels[problemUIDLabel] = string(p.UID)
	for i := range p.Spec.Access {
		a, err := c.Attach(number, target.team, i)
		if err != nil {
			return nil, resourceFailure("InvalidAccessNetwork", err.Error())
		}
		name := nadName(target.vmName, i)
		config := nadConfig(name, c.Bridge, a)
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(nadGVK)
		err = reader.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: name}, obj)
		create := apierrors.IsNotFound(err)
		if create {
			obj.SetName(name)
			obj.SetNamespace(p.Namespace)
			obj.SetOwnerReferences([]metav1.OwnerReference{owner})
		} else if err != nil {
			return nil, err
		} else if ref := metav1.GetControllerOf(obj); ref == nil || ref.UID != owner.UID || ref.Kind != owner.Kind || ref.Name != owner.Name || ref.APIVersion != owner.APIVersion || obj.GetDeletionTimestamp() != nil {
			return nil, resourceFailure("AccessNetworkConflict", "NetworkAttachmentDefinition "+name+" is occupied")
		}
		current, _, _ := unstructured.NestedString(obj.Object, "spec", "config")
		if current == config && maps.Equal(obj.GetLabels(), labels) {
			continue
		}
		obj.SetLabels(labels)
		if err := unstructured.SetNestedField(obj.Object, config, "spec", "config"); err != nil {
			return nil, err
		}
		changes = append(changes, nadChange{obj: obj, create: create, reconfigure: !create && current != config})
	}
	return changes, nil
}

func setAccessNICs(vm *virtv1.VirtualMachine, count int, servers []string, author bool) {
	s := &vm.Spec.Template.Spec
	s.Hostname = "lab"
	s.DNSPolicy = corev1.DNSNone
	s.DNSConfig = &corev1.PodDNSConfig{Nameservers: servers}
	d := &s.Domain.Devices
	d.AutoattachPodInterface = new(false)
	d.Interfaces = nil
	s.Networks = nil
	for i := range count {
		name := fmt.Sprintf("access-%d", i)
		index, _ := accessnet.NIC(i)
		d.Interfaces = append(d.Interfaces, virtv1.Interface{Name: name, Model: "virtio", MacAddress: accessnet.MAC(i), ACPIIndex: index, InterfaceBindingMethod: virtv1.InterfaceBindingMethod{Bridge: &virtv1.InterfaceBridge{}}})
		s.Networks = append(s.Networks, virtv1.Network{Name: name, NetworkSource: virtv1.NetworkSource{Multus: &virtv1.MultusNetwork{NetworkName: nadName(vm.Name, i)}}})
	}
	if author {
		d.Interfaces = append(d.Interfaces, virtv1.Interface{Name: "internet", Model: "virtio", ACPIIndex: 100, InterfaceBindingMethod: virtv1.InterfaceBindingMethod{Masquerade: &virtv1.InterfaceMasquerade{}}})
		s.Networks = append(s.Networks, virtv1.Network{Name: "internet", NetworkSource: virtv1.NetworkSource{Pod: &virtv1.PodNetwork{}}})
	}
}

func accessMatches(vm, desired *virtv1.VirtualMachine) bool {
	current, want := &vm.Spec.Template.Spec, &desired.Spec.Template.Spec
	if current.Hostname != want.Hostname || current.DNSPolicy != want.DNSPolicy {
		return false
	}
	if current.DNSConfig == nil || !slices.Equal(current.DNSConfig.Nameservers, want.DNSConfig.Nameservers) {
		return false
	}
	devices := &current.Domain.Devices
	if devices.AutoattachPodInterface == nil || *devices.AutoattachPodInterface {
		return false
	}
	return slices.EqualFunc(devices.Interfaces, want.Domain.Devices.Interfaces, interfaceMatches) &&
		slices.EqualFunc(current.Networks, want.Networks, networkMatches)
}

// koctoが決めないMACアドレスなど、KubeVirtが補う値は比べない。
func interfaceMatches(a, b virtv1.Interface) bool {
	return (b.MacAddress == "" || a.MacAddress == b.MacAddress) && a.Name == b.Name && a.Model == b.Model && a.ACPIIndex == b.ACPIIndex &&
		(a.Bridge == nil) == (b.Bridge == nil) && (a.Masquerade == nil) == (b.Masquerade == nil)
}

func networkMatches(a, b virtv1.Network) bool {
	return a.Name == b.Name && (a.Pod == nil) == (b.Pod == nil) && ptr.Equal(a.Multus, b.Multus)
}

func validateTeams(cfg accessnet.Config, p *lab.Problem, c *lab.ProblemChallenge) error {
	var numbers []int
	for _, t := range c.Spec.Teams {
		if t.TeamNumber == nil {
			return fmt.Errorf("team %q requires a number", t.ID)
		}
		n := int(*t.TeamNumber)
		numbers = append(numbers, n)
		for i := range p.Spec.Access {
			if _, err := cfg.Attach(int(*p.Spec.ProblemNumber), n, i); err != nil {
				return err
			}
		}
	}
	return cfg.ValidateTeams(numbers)
}

// recordAccessNetworkは、出題中に使う設定をflagから写す。
func recordAccessNetwork(c accessnet.Config) *lab.AccessNetworkStatus {
	return &lab.AccessNetworkStatus{
		Bridge: c.Bridge, VLANBase: int32(c.VLANBase), VLANTeamStride: int32(c.VLANTeamStride),
		TeamNameservers: slices.Clone(c.TeamNameservers),
	}
}

// ensureTeamAccessは、チームVMを作問用のネットワークからチームのネットワークへ切り替える。
func (r *ProblemChallengeReconciler) ensureTeamAccess(ctx context.Context, p *lab.Problem, c *lab.ProblemChallenge, id string, vm *virtv1.VirtualMachine, initial bool) error {
	recorded := c.Status.AccessNetwork
	index := slices.IndexFunc(c.Spec.Teams, func(t lab.ProblemChallengeTeamSpec) bool { return t.ID == id })
	if recorded == nil || index < 0 || c.Spec.Teams[index].TeamNumber == nil {
		return resourceFailure("AccessNetworkMissing", "The Challenge has no recorded access network for this team")
	}
	if !initial && !usesTeamNetworks(vm, len(p.Spec.Access)) {
		return resourceFailure("ResourceConflict", "Team VM references another network")
	}
	number := int(*c.Spec.Teams[index].TeamNumber)
	config := accessnet.Config{Bridge: recorded.Bridge, VLANBase: int(recorded.VLANBase), VLANTeamStride: int(recorded.VLANTeamStride)}
	last, err := config.Attach(int(*p.Spec.ProblemNumber), number, len(p.Spec.Access)-1)
	if err != nil {
		return resourceFailure("InvalidAccessNetwork", err.Error())
	}
	if err := ensureNADs(ctx, r.reader(), r.Client, config, nadTarget{p, challengeOwner(c), challengeLabels(c, id), vm.Name, number}); err != nil {
		return err
	}
	if initial {
		servers := recorded.TeamNameservers
		if len(servers) == 0 {
			servers = []string{last.Gateway.String()}
		}
		setAccessNICs(vm, len(p.Spec.Access), servers, false)
	}
	return nil
}

func usesTeamNetworks(vm *virtv1.VirtualMachine, count int) bool {
	networks := vm.Spec.Template.Spec.Networks
	if len(networks) != count {
		return false
	}
	for i, n := range networks {
		if n.Multus == nil || n.Multus.NetworkName != nadName(vm.Name, i) {
			return false
		}
	}
	return true
}
