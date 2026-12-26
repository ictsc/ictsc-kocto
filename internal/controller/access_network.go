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
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	virtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	lab "github.com/ictsc/ictsc-kocto/api/v1alpha1"
	"github.com/ictsc/ictsc-kocto/internal/accessnet"
)

const (
	problemNumberLabel      = "lab.icttoracon.net/problem-number"
	accessAttachedCondition = "AccessAttached"
)

var nadGVK = schema.GroupVersionKind{Group: "k8s.cni.cncf.io", Version: "v1", Kind: "NetworkAttachmentDefinition"}

func nadName(vm string, i int) string { return fmt.Sprintf("%s-net-%d", vm, i) }

func nadConfig(name, bridge string, a accessnet.Attachment) string {
	data, _ := json.Marshal(map[string]any{
		"cniVersion": "0.4.0", "name": name, "plugins": []any{
			map[string]any{"type": "bridge", "bridge": bridge, "vlan": a.VLAN, "ipam": map[string]any{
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

func ensureNADs(ctx context.Context, reader client.Reader, w client.Writer, c accessnet.Config, target nadTarget) error {
	p, owner, labels := target.problem, target.owner, target.labels
	number := int(*p.Spec.ProblemNumber)
	labels[problemNumberLabel] = strconv.Itoa(number)
	labels[problemUIDLabel] = string(p.UID)
	for i := range p.Spec.Access {
		a, err := c.Attach(number, target.team, i)
		if err != nil {
			return resourceFailure("InvalidAccessNetwork", err.Error())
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
			return err
		} else if ref := metav1.GetControllerOf(obj); ref == nil || ref.UID != owner.UID || ref.Kind != owner.Kind || ref.Name != owner.Name || ref.APIVersion != owner.APIVersion || obj.GetDeletionTimestamp() != nil {
			return resourceFailure("ResourceConflict", "NetworkAttachmentDefinition "+name+" is occupied")
		}
		current, _, _ := unstructured.NestedString(obj.Object, "spec", "config")
		if current == config && maps.Equal(obj.GetLabels(), labels) {
			continue
		}
		obj.SetLabels(labels)
		if err := unstructured.SetNestedField(obj.Object, config, "spec", "config"); err != nil {
			return err
		}
		if create {
			err = w.Create(ctx, obj)
		} else {
			err = w.Update(ctx, obj)
		}
		if err != nil {
			return err
		}
	}
	return nil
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
		d.Interfaces = append(d.Interfaces, virtv1.Interface{Name: name, Model: "virtio", ACPIIndex: index, InterfaceBindingMethod: virtv1.InterfaceBindingMethod{Bridge: &virtv1.InterfaceBridge{}}})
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

// KubeVirtが補うMACアドレスなどは比べない。
func interfaceMatches(a, b virtv1.Interface) bool {
	return a.Name == b.Name && a.Model == b.Model && a.ACPIIndex == b.ACPIIndex &&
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

// ensureTeamAccessは、チームVMを作問用のネットワークからチームのネットワークへ切り替える。
// 設定が直るまでこのチームの起動を待つときはfalseを返す。
func (r *ProblemChallengeReconciler) ensureTeamAccess(ctx context.Context, p *lab.Problem, c *lab.ProblemChallenge, team *lab.ProblemChallengeTeamStatus, vm *virtv1.VirtualMachine, initial bool) (bool, error) {
	spec := &vm.Spec.Template.Spec
	if !initial {
		connected := false
		for i, n := range spec.Networks {
			if n.Multus == nil {
				continue
			}
			connected = true
			if i >= len(p.Spec.Access) || n.Multus.NetworkName != nadName(vm.Name, i) {
				return false, resourceFailure("ResourceConflict", "Team VM references another network")
			}
		}
		if !connected {
			if apiMeta.FindStatusCondition(team.Conditions, accessAttachedCondition) == nil {
				teamCondition(c, team, accessAttachedCondition, false, "NotAttached", "The team VM was started without access networks")
			}
			return true, nil
		}
	}
	number, reason, message := r.teamNumber(c, team.ID, initial)
	if reason != "" {
		if initial {
			dropAuthorNetworks(p, spec)
			teamCondition(c, team, accessAttachedCondition, false, reason, message)
		}
		return true, nil
	}
	last, err := r.Access.Attach(int(*p.Spec.ProblemNumber), number, len(p.Spec.Access)-1)
	if err != nil {
		// 設定の誤りは直せるため、チームを失敗にしない。起動済みなら今のNADを使い続ける。
		if initial {
			teamCondition(c, team, "Ready", false, "InvalidAccessNetwork", err.Error())
			return false, nil
		}
		logf.FromContext(ctx).Error(err, "Keeping the current access networks", "team", team.ID)
		return true, nil
	}
	if err := ensureNADs(ctx, r.reader(), r.Client, r.Access, nadTarget{p, challengeOwner(c), challengeLabels(c, team.ID), vm.Name, number}); err != nil {
		return false, err
	}
	if initial {
		servers := r.Access.TeamNameservers
		if len(servers) == 0 {
			servers = []string{last.Gateway.String()}
		}
		setAccessNICs(vm, len(p.Spec.Access), servers, false)
	}
	teamCondition(c, team, accessAttachedCondition, true, "Attached", "The team VM uses its access networks")
	return true, nil
}

// teamNumberは、NICを付けられないときに理由を返す。番号の重複は、起動前にだけ確かめる。
func (r *ProblemChallengeReconciler) teamNumber(c *lab.ProblemChallenge, id string, initial bool) (number int, reason, message string) {
	if !r.Access.Enabled() {
		return 0, "AccessNetworkDisabled", "The manager runs without --access-bridge"
	}
	for _, t := range c.Spec.Teams {
		if t.ID != id || t.TeamNumber == nil {
			continue
		}
		if initial && teamNumberConflicts(r.Access, c, *t.TeamNumber) {
			return 0, "TeamNumberConflict", fmt.Sprintf("Team number %d is not unique or is reserved for authoring", *t.TeamNumber)
		}
		return int(*t.TeamNumber), "", ""
	}
	return 0, "TeamNumberMissing", "The team has no teamNumber"
}

func teamNumberConflicts(cfg accessnet.Config, c *lab.ProblemChallenge, number int32) bool {
	uses := 0
	for _, t := range c.Spec.Teams {
		if t.TeamNumber != nil && *t.TeamNumber == number {
			uses++
		}
	}
	return uses > 1 || int(number) == cfg.AuthorTeam
}

// dropAuthorNetworksは、無効化前のスナップショットから作問用ネットワークを引き継がないようにする。
func dropAuthorNetworks(p *lab.Problem, spec *virtv1.VirtualMachineInstanceSpec) {
	author, _ := problemResourceNames(p)
	if len(spec.Networks) == 0 || spec.Networks[0].Multus == nil || spec.Networks[0].Multus.NetworkName != nadName(author, 0) {
		return
	}
	spec.Networks = nil
	spec.Domain.Devices.Interfaces = nil
	spec.Hostname = ""
	spec.DNSPolicy = ""
	spec.DNSConfig = nil
}
