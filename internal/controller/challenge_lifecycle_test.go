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
	"errors"
	"fmt"

	labv1alpha1 "github.com/ictsc/ictsc-kocto/api/v1alpha1"
	"github.com/ictsc/ictsc-kocto/internal/bundle"
	csiv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/events"
	clonev1 "kubevirt.io/api/clone/v1beta1"
	virtv1 "kubevirt.io/api/core/v1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"k8s.io/utils/ptr"
)

type challengeFixture struct {
	*problemFixture
	challenge  *labv1alpha1.ProblemChallenge
	reconciler *ProblemChallengeReconciler
	starts     map[string]int
	stops      map[string]int
}

type deletingAfterProblemLockReader struct {
	client.Reader
	problemKey types.NamespacedName
}

func (r deletingAfterProblemLockReader) Get(ctx context.Context, key types.NamespacedName, object client.Object, options ...client.GetOption) error {
	if err := r.Reader.Get(ctx, key, object, options...); err != nil {
		return err
	}
	problem, ok := object.(*labv1alpha1.Problem)
	if ok && key == r.problemKey && problem.Status.ActiveChallenge != nil {
		deleting := metav1.Now()
		problem.DeletionTimestamp = &deleting
	}
	return nil
}

func newChallengeFixture() *challengeFixture {
	author := newProblemFixture()
	author.boot()
	scheme := author.client.Scheme()
	Expect(clonev1.AddToScheme(scheme)).To(Succeed())
	Expect(snapshotv1.AddToScheme(scheme)).To(Succeed())
	Expect(csiv1.AddToScheme(scheme)).To(Succeed())
	c := &labv1alpha1.ProblemChallenge{ObjectMeta: metav1.ObjectMeta{Name: "round", Namespace: "default", UID: "challenge-uid", Generation: 1}, Spec: labv1alpha1.ProblemChallengeSpec{ProblemRef: labv1alpha1.ProblemReference{Name: author.problem.Name}, Placement: labv1alpha1.ProblemChallengePlacementSpec{NodeSelector: map[string]string{"kubernetes.io/hostname": "worker"}}, Teams: []labv1alpha1.ProblemChallengeTeamSpec{{ID: "a"}, {ID: "b"}}}}
	counter := 100
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjectTracker(k8stesting.NewObjectTracker(scheme, serializer.NewCodecFactory(scheme).UniversalDecoder())).
		WithObjects(author.problem, author.vm(), author.disk(), func() *corev1.PersistentVolumeClaim {
			p := &corev1.PersistentVolumeClaim{}
			Expect(author.client.Get(ctx, client.ObjectKeyFromObject(author.disk()), p)).To(Succeed())
			return p
		}(), c, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Labels: map[string]string{"kubernetes.io/hostname": "worker"}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}).
		WithStatusSubresource(&labv1alpha1.Problem{}, &labv1alpha1.ProblemChallenge{}, &virtv1.VirtualMachine{}, &virtv1.VirtualMachineInstance{}, &cdiv1.DataVolume{}, &corev1.PersistentVolumeClaim{}, &corev1.Node{}, &clonev1.VirtualMachineClone{}, &snapshotv1.VirtualMachineSnapshot{}, &snapshotv1.VirtualMachineSnapshotContent{}, &snapshotv1.VirtualMachineRestore{}, &csiv1.VolumeSnapshot{}, &csiv1.VolumeSnapshotContent{}).
		WithIndex(&labv1alpha1.ProblemChallenge{}, challengeProblemIndex, func(object client.Object) []string {
			return []string{object.(*labv1alpha1.ProblemChallenge).Spec.ProblemRef.Name}
		}).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, cl client.WithWatch, object client.Object, options ...client.CreateOption) error {
			counter++
			object.SetUID(types.UID(fmt.Sprintf("resource-%d", counter)))
			object.SetGeneration(1)
			return cl.Create(ctx, object, options...)
		}}).Build()
	author.client = cl
	author.reconciler.Client = cl
	author.reconciler.APIReader = cl
	f := &challengeFixture{problemFixture: author, challenge: c, starts: map[string]int{}, stops: map[string]int{}}
	f.reconciler = &ProblemChallengeReconciler{Client: cl, APIReader: cl, Scheme: scheme, StartVM: f.start, StopVM: func(_ context.Context, vm *virtv1.VirtualMachine) error {
		f.stops[vm.Name]++
		return nil
	}}
	return f
}

func (f *challengeFixture) reconcileChallenge() {
	_, err := f.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.challenge)})
	Expect(err).NotTo(HaveOccurred())
	err = f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), f.challenge)
	Expect(err == nil || apierrors.IsNotFound(err)).To(BeTrue())
}

func (f *challengeFixture) start(ctx context.Context, vm *virtv1.VirtualMachine) error {
	f.starts[vm.Name]++
	vmi := &virtv1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{Name: vm.Name, Namespace: vm.Namespace, Labels: vm.Spec.Template.ObjectMeta.Labels, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(vm, virtv1.GroupVersion.WithKind("VirtualMachine"))}}, Spec: vm.Spec.Template.Spec, Status: virtv1.VirtualMachineInstanceStatus{Phase: virtv1.Running, NodeName: "worker"}}
	if err := f.client.Create(ctx, vmi); err != nil {
		return err
	}
	vm.Status.Ready = true
	vm.Status.ObservedGeneration = vm.Generation
	return f.client.Status().Update(ctx, vm)
}

func (f *challengeFixture) snapshot() *snapshotv1.VirtualMachineSnapshot {
	object := &snapshotv1.VirtualMachineSnapshot{}
	Expect(f.client.Get(ctx, types.NamespacedName{Name: challengeSnapshotName(f.challenge), Namespace: f.challenge.Namespace}, object)).To(Succeed())
	return object
}

func (f *challengeFixture) quiesce() {
	f.reconcileChallenge()
	f.reconcile()
	f.reconcileChallenge()
}

func (f *challengeFixture) finishSnapshot() {
	s := f.snapshot()
	vm := f.vm()
	sourcePVC := &corev1.PersistentVolumeClaim{}
	Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.disk()), sourcePVC)).To(Succeed())
	content := &snapshotv1.VirtualMachineSnapshotContent{ObjectMeta: metav1.ObjectMeta{Name: challengeSnapshotContentName(s.UID), Namespace: "default"}, Spec: snapshotv1.VirtualMachineSnapshotContentSpec{VirtualMachineSnapshotName: &s.Name, Source: snapshotv1.SourceSpec{VirtualMachine: &snapshotv1.VirtualMachine{ObjectMeta: vm.ObjectMeta, Spec: vm.Spec}}, VolumeBackups: []snapshotv1.VolumeBackup{{VolumeName: "root", PersistentVolumeClaim: snapshotv1.PersistentVolumeClaim{ObjectMeta: sourcePVC.ObjectMeta, Spec: sourcePVC.Spec}, VolumeSnapshotName: ptr.To("saved-volume")}}}, Status: &snapshotv1.VirtualMachineSnapshotContentStatus{ReadyToUse: ptr.To(true)}}
	if f.problem.Status.BundleRef != nil {
		bundlePVC := &corev1.PersistentVolumeClaim{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: problemBundleName(f.problem), Namespace: "default"}, bundlePVC)).To(Succeed())
		content.Spec.VolumeBackups = append(content.Spec.VolumeBackups, snapshotv1.VolumeBackup{VolumeName: "bundle", PersistentVolumeClaim: snapshotv1.PersistentVolumeClaim{ObjectMeta: bundlePVC.ObjectMeta, Spec: bundlePVC.Spec}, VolumeSnapshotName: ptr.To("saved-bundle-volume")})
	}
	Expect(f.client.Create(ctx, content)).To(Succeed())
	volume := &csiv1.VolumeSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "saved-volume", Namespace: "default", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(content, snapshotv1.SchemeGroupVersion.WithKind("VirtualMachineSnapshotContent"))}}, Spec: csiv1.VolumeSnapshotSpec{Source: csiv1.VolumeSnapshotSource{PersistentVolumeClaimName: &sourcePVC.Name}}, Status: &csiv1.VolumeSnapshotStatus{ReadyToUse: ptr.To(true), BoundVolumeSnapshotContentName: ptr.To("saved-storage-content")}}
	Expect(f.client.Create(ctx, volume)).To(Succeed())
	storage := &csiv1.VolumeSnapshotContent{ObjectMeta: metav1.ObjectMeta{Name: "saved-storage-content"}, Spec: csiv1.VolumeSnapshotContentSpec{VolumeSnapshotRef: corev1.ObjectReference{Name: volume.Name, Namespace: volume.Namespace, UID: volume.UID}, DeletionPolicy: csiv1.VolumeSnapshotContentDelete, Driver: "test.csi", Source: csiv1.VolumeSnapshotContentSource{VolumeHandle: ptr.To("source-handle")}}, Status: &csiv1.VolumeSnapshotContentStatus{ReadyToUse: ptr.To(true)}}
	Expect(f.client.Create(ctx, storage)).To(Succeed())
	s.Status = &snapshotv1.VirtualMachineSnapshotStatus{SourceUID: &vm.UID, VirtualMachineSnapshotContentName: &content.Name, Phase: snapshotv1.Succeeded, ReadyToUse: ptr.To(true), SnapshotVolumes: &snapshotv1.SnapshotVolumesLists{IncludedVolumes: []string{"root"}}}
	if f.problem.Status.BundleRef != nil {
		bundleName := problemBundleName(f.problem)
		bundle := &csiv1.VolumeSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "saved-bundle-volume", Namespace: "default", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(content, snapshotv1.SchemeGroupVersion.WithKind("VirtualMachineSnapshotContent"))}}, Spec: csiv1.VolumeSnapshotSpec{Source: csiv1.VolumeSnapshotSource{PersistentVolumeClaimName: &bundleName}}, Status: &csiv1.VolumeSnapshotStatus{ReadyToUse: ptr.To(true), BoundVolumeSnapshotContentName: ptr.To("saved-bundle-storage")}}
		Expect(f.client.Create(ctx, bundle)).To(Succeed())
		bundleStorage := &csiv1.VolumeSnapshotContent{ObjectMeta: metav1.ObjectMeta{Name: "saved-bundle-storage"}, Spec: csiv1.VolumeSnapshotContentSpec{VolumeSnapshotRef: corev1.ObjectReference{Name: bundle.Name, Namespace: bundle.Namespace, UID: bundle.UID}, DeletionPolicy: csiv1.VolumeSnapshotContentDelete, Driver: "test.csi", Source: csiv1.VolumeSnapshotContentSource{VolumeHandle: ptr.To("bundle-handle")}}, Status: &csiv1.VolumeSnapshotContentStatus{ReadyToUse: ptr.To(true)}}
		Expect(f.client.Create(ctx, bundleStorage)).To(Succeed())
		s.Status.SnapshotVolumes.IncludedVolumes = append(s.Status.SnapshotVolumes.IncludedVolumes, "bundle")
	}
	Expect(f.client.Status().Update(ctx, s)).To(Succeed())
	f.reconcileChallenge()
}

// KubeVirtがSnapshotを復元する部分だけを模擬し、controllerが生成したJSON patchesも実際に適用する。
func (f *challengeFixture) finishClone(id string) *virtv1.VirtualMachine {
	cloneName, vmName, pvcName := challengeTeamNames(f.challenge, id)
	clone := &clonev1.VirtualMachineClone{}
	Expect(f.client.Get(ctx, types.NamespacedName{Name: cloneName, Namespace: "default"}, clone)).To(Succeed())
	source := f.vm().DeepCopy()
	source.Name = vmName
	source.UID = ""
	source.ResourceVersion = ""
	source.Generation = 0
	source.Finalizers = nil
	source.Status = virtv1.VirtualMachineStatus{}
	source.OwnerReferences = nil
	source.Labels = nil
	source.Spec.Template.ObjectMeta.Labels = nil
	source.Annotations = map[string]string{"restore.kubevirt.io/lastRestoreUID": "tmp-restore-" + string(clone.UID) + "-restored-uid"}
	data, err := json.Marshal(source)
	Expect(err).NotTo(HaveOccurred())
	patchData := []byte("[")
	for index, patch := range clone.Spec.Patches {
		if index != 0 {
			patchData = append(patchData, ',')
		}
		patchData = append(patchData, []byte(patch)...)
	}
	patchData = append(patchData, ']')
	patch, err := jsonpatch.DecodePatch(patchData)
	Expect(err).NotTo(HaveOccurred())
	data, err = patch.Apply(data)
	Expect(err).NotTo(HaveOccurred())
	vm := &virtv1.VirtualMachine{}
	Expect(json.Unmarshal(data, vm)).To(Succeed())
	vm.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = pvcName
	if f.problem.Status.BundleRef != nil {
		vm.Spec.Template.Spec.Volumes[1].PersistentVolumeClaim.ClaimName = vmName + "-bundle"
	}
	Expect(f.client.Create(ctx, vm)).To(Succeed())
	sourcePVC := &corev1.PersistentVolumeClaim{}
	Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.disk()), sourcePVC)).To(Succeed())
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: pvcName, Annotations: map[string]string{restoreNameAnnotation: "tmp-restore-" + string(clone.UID), lastRestoreAnnotation: "tmp-restore-" + string(clone.UID) + "-test"}, Namespace: "default"}, Spec: *sourcePVC.Spec.DeepCopy(), Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}}
	pvc.Spec.DataSource = &corev1.TypedLocalObjectReference{APIGroup: ptr.To("snapshot.storage.k8s.io"), Kind: "VolumeSnapshot", Name: "saved-volume"}
	pvc.Spec.VolumeName = "team-pv-" + id
	Expect(f.client.Create(ctx, pvc)).To(Succeed())
	if f.problem.Status.BundleRef != nil {
		bundleSource := &corev1.PersistentVolumeClaim{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: problemBundleName(f.problem), Namespace: "default"}, bundleSource)).To(Succeed())
		bundlePVC := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: vmName + "-bundle", Annotations: map[string]string{restoreNameAnnotation: "tmp-restore-" + string(clone.UID), lastRestoreAnnotation: "tmp-restore-" + string(clone.UID) + "-test"}, Namespace: "default"}, Spec: *bundleSource.Spec.DeepCopy(), Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}}
		bundlePVC.Spec.DataSource = &corev1.TypedLocalObjectReference{APIGroup: ptr.To("snapshot.storage.k8s.io"), Kind: "VolumeSnapshot", Name: "saved-bundle-volume"}
		bundlePVC.Spec.VolumeName = "team-bundle-pv-" + id
		Expect(f.client.Create(ctx, bundlePVC)).To(Succeed())
	}
	clone.Status.Phase = clonev1.Succeeded
	clone.Status.TargetName = &vmName
	Expect(f.client.Status().Update(ctx, clone)).To(Succeed())
	return vm
}

// teamVMI returns the VMI that the fixture copied from the VM template at the first start.
func (f *challengeFixture) teamVMI(id string) *virtv1.VirtualMachineInstance {
	_, name, _ := challengeTeamNames(f.challenge, id)
	vmi := &virtv1.VirtualMachineInstance{}
	Expect(f.client.Get(ctx, types.NamespacedName{Name: name, Namespace: f.challenge.Namespace}, vmi)).To(Succeed())
	return vmi
}

func (f *challengeFixture) bootTeams() {
	f.quiesce()
	f.finishSnapshot()
	f.finishClone("a")
	f.finishClone("b")
	f.reconcileChallenge()
	f.reconcileChallenge()
}

func (f *challengeFixture) enableBundle() *corev1.PersistentVolumeClaim {
	f.problem.Status.BundleRef = &labv1alpha1.ProblemBundleReference{SourceHash: bundle.SourceHash(f.problem.Spec), BuilderImage: "builder", StorageClassName: "test", Ready: true}
	pvc := problemBundlePVC(f.problem)
	Expect(controllerutil.SetControllerReference(f.problem, pvc, f.client.Scheme())).To(Succeed())
	pvc.Status.Phase = corev1.ClaimBound
	Expect(f.client.Create(ctx, pvc)).To(Succeed())
	Expect(f.client.Status().Update(ctx, pvc)).To(Succeed())
	f.problem.Status.BundleRef.PVCUID = pvc.UID
	Expect(f.client.Status().Update(ctx, f.problem)).To(Succeed())
	vm := f.vm()
	vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, virtv1.Volume{Name: "bundle", VolumeSource: virtv1.VolumeSource{PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name}}}})
	vm.Spec.Template.Spec.Domain.Devices.Disks = append(vm.Spec.Template.Spec.Domain.Devices.Disks, virtv1.Disk{Name: "bundle", DiskDevice: virtv1.DiskDevice{Disk: &virtv1.DiskTarget{Bus: virtv1.DiskBusVirtio, ReadOnly: true}}})
	Expect(f.client.Update(ctx, vm)).To(Succeed())
	return pvc
}

var _ = Describe("Challenge lifecycle", func() {
	It("snapshots and restores independent read-only bundles for two teams", func() {
		f := newChallengeFixture()
		pvc := f.enableBundle()
		f.bootTeams()
		Expect(f.challenge.Status.SourceProblem.BundlePVCUID).To(Equal(pvc.UID))
		Expect(f.challenge.Status.SnapshotRef.BundleVolumeSnapshotRef).NotTo(BeNil())
		Expect(f.challenge.Status.SnapshotRef.BundleVolumeSnapshotContentRef).NotTo(BeNil())
		Expect(f.challenge.Status.Teams).To(HaveLen(2))
		Expect(f.challenge.Status.Teams[0].BundlePVCRef).NotTo(BeNil())
		Expect(f.challenge.Status.Teams[1].BundlePVCRef).NotTo(BeNil())
		Expect(f.challenge.Status.Teams[0].BundlePVCRef.UID).NotTo(Equal(f.challenge.Status.Teams[1].BundlePVCRef.UID))
		for _, team := range f.challenge.Status.Teams {
			Expect(apiMeta.IsStatusConditionTrue(team.Conditions, "Ready")).To(BeTrue())
		}
	})
	It("does not adopt a replacement bundle PVC", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.bootTeams()
		team := f.challenge.Status.Teams[0]
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: team.BundlePVCRef.Name, Namespace: "default"}, pvc)).To(Succeed())
		Expect(f.client.Delete(ctx, pvc)).To(Succeed())
		pvc.ResourceVersion = ""
		pvc.UID = ""
		pvc.OwnerReferences = nil
		Expect(f.client.Create(ctx, pvc)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Teams[0].Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(pvc), pvc)).To(Succeed())
		Expect(ownedByChallenge(pvc, f.challenge)).To(BeFalse())
	})
	It("fails when the restored bundle disk becomes writable after a controller restart", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.bootTeams()
		team := f.challenge.Status.Teams[0]
		vm := &virtv1.VirtualMachine{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: team.VMRef.Name, Namespace: "default"}, vm)).To(Succeed())
		vm.Spec.Template.Spec.Domain.Devices.Disks[1].Disk.ReadOnly = false
		Expect(f.client.Update(ctx, vm)).To(Succeed())
		f.reconciler = &ProblemChallengeReconciler{Client: f.client, APIReader: f.client, Scheme: f.client.Scheme(), StartVM: f.start}
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Teams[0].Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(f.starts[vm.Name]).To(Equal(1))
	})
	It("fails closed if the bundle PVC is replaced after the author is locked", func() {
		f := newChallengeFixture()
		original := f.enableBundle()
		f.reconcileChallenge()
		f.reconcile()
		Expect(f.client.Delete(ctx, original)).To(Succeed())
		original.ResourceVersion = ""
		original.UID = ""
		Expect(f.client.Create(ctx, original)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).NotTo(BeNil())
	})
	It("does not lock or stop an author VM with a stale Ready condition and unsafe bundle mount", func() {
		f := newChallengeFixture()
		f.enableBundle()
		vm := f.vm()
		vm.Spec.Template.Spec.Volumes[1].PersistentVolumeClaim.ReadOnly = true
		Expect(f.client.Update(ctx, vm)).To(Succeed())
		vm.Status.Ready = true
		vm.Status.ObservedGeneration = vm.Generation
		Expect(f.client.Status().Update(ctx, vm)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Accepted").Reason).To(Equal("ProblemNotReady"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).To(BeNil())
		Expect(*f.vm().Spec.RunStrategy).To(Equal(virtv1.RunStrategyAlways))
	})
	It("keeps the author locked if the bundle source identity changes", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.reconcileChallenge()
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		f.problem.Status.BundleRef.SourceHash = "different"
		Expect(f.client.Status().Update(ctx, f.problem)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Failed").Reason).To(Equal("SourceProblemChanged"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).NotTo(BeNil())
	})
	It("rechecks the bundle source hash before creating a snapshot", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.reconcileChallenge()
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		f.problem.Status.BundleRef.SourceHash = "changed-after-lock"
		_, ready, _, err := f.reconciler.ensureSnapshot(ctx, f.challenge, f.problem)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeFalse())
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), f.challenge)).To(Succeed())
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(apierrors.IsNotFound(f.client.Get(ctx, types.NamespacedName{Name: challengeSnapshotName(f.challenge), Namespace: "default"}, &snapshotv1.VirtualMachineSnapshot{}))).To(BeTrue())
	})
	It("rechecks the author disk layout after acquiring the lock", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.reconcileChallenge()
		f.reconcile()
		vm := f.vm()
		vm.Spec.Template.Spec.Domain.Devices.Disks[1].Disk.ReadOnly = false
		Expect(f.client.Update(ctx, vm)).To(Succeed())

		f.reconcileChallenge()

		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Failed").Message).To(Equal("Author VM volumes changed while locked"))
		key := types.NamespacedName{Name: challengeSnapshotName(f.challenge), Namespace: f.challenge.Namespace}
		Expect(f.client.Get(ctx, key, &snapshotv1.VirtualMachineSnapshot{})).To(MatchError(apierrors.IsNotFound, "snapshot absent"))
	})
	It("reports the missing bundle when only the root backup was captured", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.quiesce()
		f.finishSnapshot()
		content := &snapshotv1.VirtualMachineSnapshotContent{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: f.challenge.Status.SnapshotRef.ContentRef.Name, Namespace: f.challenge.Namespace}, content)).To(Succeed())
		content.Spec.VolumeBackups = content.Spec.VolumeBackups[:1]
		Expect(f.client.Update(ctx, content)).To(Succeed())

		f.reconcileChallenge()

		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Failed").Reason).To(Equal("BundleDiskExcluded"))
	})
	It("diagnoses a replacement Problem before checking its bundle", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.reconcileChallenge()
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		// The fake client does not run the Problem's finalization controller.
		f.problem.Finalizers = nil
		Expect(f.client.Update(ctx, f.problem)).To(Succeed())
		Expect(f.client.Delete(ctx, f.problem)).To(Succeed())
		replacement := &labv1alpha1.Problem{ObjectMeta: metav1.ObjectMeta{Name: f.problem.Name, Namespace: f.problem.Namespace}, Spec: f.problem.Spec}
		Expect(f.client.Create(ctx, replacement)).To(Succeed())

		f.reconcileChallenge()

		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Failed").Message).To(Equal("Problem identity or generation changed"))
	})
	It("rejects a snapshot whose saved bundle disk is writable", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.quiesce()
		f.finishSnapshot()
		content := &snapshotv1.VirtualMachineSnapshotContent{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: f.challenge.Status.SnapshotRef.ContentRef.Name, Namespace: "default"}, content)).To(Succeed())
		content.Spec.Source.VirtualMachine.Spec.Template.Spec.Domain.Devices.Disks[1].Disk.ReadOnly = false
		Expect(f.client.Update(ctx, content)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(f.starts).To(BeEmpty())

		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for range 12 {
			f.reconcileChallenge()
		}
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), &labv1alpha1.ProblemChallenge{})).To(MatchError(apierrors.IsNotFound, "challenge removed"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).To(BeNil())
	})
	It("rejects a snapshot with a read-only host-side bundle PVC mount", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.quiesce()
		f.finishSnapshot()
		content := &snapshotv1.VirtualMachineSnapshotContent{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: f.challenge.Status.SnapshotRef.ContentRef.Name, Namespace: "default"}, content)).To(Succeed())
		content.Spec.Source.VirtualMachine.Spec.Template.Spec.Volumes[1].PersistentVolumeClaim.ReadOnly = true
		Expect(f.client.Update(ctx, content)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(f.starts).To(BeEmpty())
	})
	It("rejects a restored team VM with a read-only host-side bundle PVC mount", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.quiesce()
		f.finishSnapshot()
		vm := f.finishClone("a")
		vm.Spec.Template.Spec.Volumes[1].PersistentVolumeClaim.ReadOnly = true
		Expect(f.client.Update(ctx, vm)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Teams[0].Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(f.starts).To(BeEmpty())
	})
	It("waits for the bundle CSI snapshot before starting team VMs", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.quiesce()
		f.finishSnapshot()
		volume := &csiv1.VolumeSnapshot{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: "saved-bundle-volume", Namespace: "default"}, volume)).To(Succeed())
		volume.Status.ReadyToUse = ptr.To(false)
		Expect(f.client.Status().Update(ctx, volume)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "SnapshotReady").Reason).To(Equal("SnapshotPending"))
		Expect(f.starts).To(BeEmpty())
	})
	It("rejects removal of a recorded bundle snapshot from snapshot content", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.quiesce()
		f.finishSnapshot()
		content := &snapshotv1.VirtualMachineSnapshotContent{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: f.challenge.Status.SnapshotRef.ContentRef.Name, Namespace: "default"}, content)).To(Succeed())
		content.Spec.VolumeBackups[1].VolumeSnapshotName = nil
		Expect(f.client.Update(ctx, content)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(f.starts).To(BeEmpty())
	})
	It("rejects loss of a recorded bundle CSI snapshot binding", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.quiesce()
		f.finishSnapshot()
		volume := &csiv1.VolumeSnapshot{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: "saved-bundle-volume", Namespace: "default"}, volume)).To(Succeed())
		volume.Status.BoundVolumeSnapshotContentName = nil
		Expect(f.client.Status().Update(ctx, volume)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(f.starts).To(BeEmpty())
	})
	It("records the adopted root PVC even when the bundle PVC is missing", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.quiesce()
		f.finishSnapshot()
		vm := f.finishClone("a")
		key := types.NamespacedName{Name: vm.Name + "-bundle", Namespace: vm.Namespace}
		bundle := &corev1.PersistentVolumeClaim{}
		Expect(f.client.Get(ctx, key, bundle)).To(Succeed())
		Expect(f.client.Delete(ctx, bundle)).To(Succeed())

		f.reconcileChallenge()

		team := f.challenge.Status.Teams[0]
		Expect(apiMeta.FindStatusCondition(team.Conditions, "Failed").Reason).To(Equal("DiskMissing"))
		Expect(team.PVCRef).NotTo(BeNil())
		Expect(team.BundlePVCRef).To(BeNil())
	})
	It("rejects a team bundle restored from an unrelated snapshot", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.quiesce()
		f.finishSnapshot()
		f.finishClone("a")
		_, vmName, _ := challengeTeamNames(f.challenge, "a")
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: vmName + "-bundle", Namespace: "default"}, pvc)).To(Succeed())
		pvc.Spec.DataSource.Name = "unrelated-snapshot"
		Expect(f.client.Update(ctx, pvc)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Teams[0].Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(f.starts).To(BeEmpty())
	})
	It("rejects a bundle PVC with conflicting data source fields", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.quiesce()
		f.finishSnapshot()
		f.finishClone("a")
		_, vmName, _ := challengeTeamNames(f.challenge, "a")
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: vmName + "-bundle", Namespace: "default"}, pvc)).To(Succeed())
		pvc.Spec.DataSourceRef = &corev1.TypedObjectReference{APIGroup: ptr.To("snapshot.storage.k8s.io"), Kind: "VolumeSnapshot", Name: "other-snapshot"}
		Expect(f.client.Update(ctx, pvc)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Teams[0].Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(f.starts).To(BeEmpty())
	})
	It("holds the author lock until both bundle snapshot contents are gone", func() {
		f := newChallengeFixture()
		bundleSource := f.enableBundle()
		f.bootTeams()
		storage := &csiv1.VolumeSnapshotContent{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: "saved-bundle-storage"}, storage)).To(Succeed())
		storage.Finalizers = []string{"test-backend-cleanup"}
		Expect(f.client.Update(ctx, storage)).To(Succeed())
		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for _, team := range f.challenge.Status.Teams {
			vmi := &virtv1.VirtualMachineInstance{}
			if f.client.Get(ctx, types.NamespacedName{Name: team.VMRef.Name, Namespace: "default"}, vmi) == nil {
				Expect(f.client.Delete(ctx, vmi)).To(Succeed())
			}
		}
		for range 12 {
			f.reconcileChallenge()
		}
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).NotTo(BeNil())
		Expect(f.client.Get(ctx, types.NamespacedName{Name: storage.Name}, storage)).To(Succeed())
		Expect(storage.DeletionTimestamp.IsZero()).To(BeFalse())
		storage.Finalizers = nil
		Expect(f.client.Update(ctx, storage)).To(Succeed())
		f.reconcileChallenge()
		Expect(apierrors.IsNotFound(f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), &labv1alpha1.ProblemChallenge{}))).To(BeTrue())
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(bundleSource), bundleSource)).To(Succeed())
	})
	It("cleans up Retain and extra backend snapshots and waits for CSI finalizers", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.quiesce()
		f.finishSnapshot()
		namespace := f.challenge.Namespace
		content := &snapshotv1.VirtualMachineSnapshotContent{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: f.challenge.Status.SnapshotRef.ContentRef.Name, Namespace: namespace}, content)).To(Succeed())
		backend := &csiv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{Name: "backend-state", Namespace: namespace, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(content, snapshotv1.SchemeGroupVersion.WithKind("VirtualMachineSnapshotContent"))}},
			Spec:       csiv1.VolumeSnapshotSpec{Source: csiv1.VolumeSnapshotSource{PersistentVolumeClaimName: ptr.To("backend-pvc")}},
		}
		Expect(f.client.Create(ctx, backend)).To(Succeed())
		content.Spec.VolumeBackups = append(content.Spec.VolumeBackups, snapshotv1.VolumeBackup{
			VolumeName: "backend", PersistentVolumeClaim: snapshotv1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "backend-pvc", UID: "backend-uid"}}, VolumeSnapshotName: &backend.Name,
		})
		Expect(f.client.Update(ctx, content)).To(Succeed())
		// Both snapshot controllers may create their content before setting the parent status.
		s := f.snapshot()
		s.Status = nil
		Expect(f.client.Status().Update(ctx, s)).To(Succeed())
		storage := &csiv1.VolumeSnapshotContent{
			ObjectMeta: metav1.ObjectMeta{Name: "snapcontent-" + string(backend.UID), Finalizers: []string{"test-backend-cleanup"}},
			Spec: csiv1.VolumeSnapshotContentSpec{
				VolumeSnapshotRef: corev1.ObjectReference{Name: backend.Name, UID: backend.UID, Namespace: namespace},
				DeletionPolicy:    csiv1.VolumeSnapshotContentRetain, Driver: "test.csi",
				Source: csiv1.VolumeSnapshotContentSource{VolumeHandle: ptr.To("backend-handle")},
			},
		}
		Expect(f.client.Create(ctx, storage)).To(Succeed())
		bundle := &csiv1.VolumeSnapshotContent{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: "saved-bundle-storage"}, bundle)).To(Succeed())
		bundle.Spec.DeletionPolicy = csiv1.VolumeSnapshotContentRetain
		Expect(f.client.Update(ctx, bundle)).To(Succeed())

		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for range 12 {
			f.reconcileChallenge()
		}

		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(bundle), bundle)).To(MatchError(apierrors.IsNotFound, "bundle content removed"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(storage), storage)).To(Succeed())
		Expect(storage.Spec.DeletionPolicy).To(Equal(csiv1.VolumeSnapshotContentDelete))
		Expect(storage.Annotations).To(HaveKey(csiSnapshotBeingDeletedAnnotation))
		Expect(storage.DeletionTimestamp.IsZero()).To(BeFalse())
		Expect(f.challenge.Status.SnapshotRef.AdditionalDisks).To(HaveLen(1))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).NotTo(BeNil())

		storage.Finalizers = nil
		Expect(f.client.Update(ctx, storage)).To(Succeed())
		f.reconcileChallenge()
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), &labv1alpha1.ProblemChallenge{})).To(MatchError(apierrors.IsNotFound, "challenge removed"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).To(BeNil())
	})
	It("recovers retained CSI content after both snapshot parents disappear", func() {
		f := newChallengeFixture()
		f.quiesce()
		f.finishSnapshot()
		ref := f.challenge.Status.SnapshotRef
		storage := &csiv1.VolumeSnapshotContent{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: ref.VolumeSnapshotContentRef.Name}, storage)).To(Succeed())
		Expect(f.client.Delete(ctx, storage)).To(Succeed())
		storage.ObjectMeta = metav1.ObjectMeta{
			Name: dynamicCSIContentName(ref.VolumeSnapshotRef.UID), Finalizers: []string{"test-csi-cleanup"},
		}
		storage.Spec.DeletionPolicy = csiv1.VolumeSnapshotContentRetain
		Expect(f.client.Create(ctx, storage)).To(Succeed())
		Expect(f.client.Delete(ctx, &csiv1.VolumeSnapshot{ObjectMeta: metav1.ObjectMeta{Name: ref.VolumeSnapshotRef.Name, Namespace: f.challenge.Namespace}})).To(Succeed())
		Expect(f.client.Delete(ctx, &snapshotv1.VirtualMachineSnapshotContent{ObjectMeta: metav1.ObjectMeta{Name: ref.ContentRef.Name, Namespace: f.challenge.Namespace}})).To(Succeed())
		Expect(f.client.Delete(ctx, f.snapshot())).To(Succeed())
		ref.VolumeSnapshotContentRef = nil
		Expect(f.client.Status().Update(ctx, f.challenge)).To(Succeed())

		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for range 4 {
			f.reconcileChallenge()
		}

		Expect(f.challenge.Status.SnapshotRef.VolumeSnapshotContentRef).To(Equal(resourceRef(storage)))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(storage), storage)).To(Succeed())
		Expect(storage.Spec.DeletionPolicy).To(Equal(csiv1.VolumeSnapshotContentDelete))
		Expect(storage.Annotations).To(HaveKey(csiSnapshotBeingDeletedAnnotation))
		Expect(storage.DeletionTimestamp.IsZero()).To(BeFalse())
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).NotTo(BeNil())

		storage.Finalizers = nil
		Expect(f.client.Update(ctx, storage)).To(Succeed())
		f.reconcileChallenge()
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), &labv1alpha1.ProblemChallenge{})).To(MatchError(apierrors.IsNotFound, "challenge removed"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).To(BeNil())
	})
	It("continues deleting other team VMs when a recorded PVC is replaced", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.bootTeams()
		a, b := f.challenge.Status.Teams[0], f.challenge.Status.Teams[1]
		pvc := &corev1.PersistentVolumeClaim{}
		key := types.NamespacedName{Name: a.BundlePVCRef.Name, Namespace: f.challenge.Namespace}
		Expect(f.client.Get(ctx, key, pvc)).To(Succeed())
		Expect(f.client.Delete(ctx, pvc)).To(Succeed())
		pvc.ResourceVersion = ""
		pvc.OwnerReferences = nil
		pvc.Annotations = nil
		Expect(f.client.Create(ctx, pvc)).To(Succeed())

		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for range 4 {
			f.reconcileChallenge()
		}

		Expect(f.client.Get(ctx, types.NamespacedName{Name: a.VMRef.Name, Namespace: key.Namespace}, &virtv1.VirtualMachine{})).To(Succeed())
		Expect(f.client.Get(ctx, types.NamespacedName{Name: b.VMRef.Name, Namespace: key.Namespace}, &virtv1.VirtualMachine{})).To(MatchError(apierrors.IsNotFound, "other team VM removed"))
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Deleting").Reason).To(Equal("ResourceConflict"))
		Expect(f.client.Get(ctx, key, pvc)).To(Succeed())
		Expect(pvc.OwnerReferences).To(BeEmpty())

		var reasons []string
		f.reconciler.Client = interceptor.NewClient(f.client.(client.WithWatch), interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if challenge, ok := obj.(*labv1alpha1.ProblemChallenge); ok && subresource == "status" {
					reasons = append(reasons, apiMeta.FindStatusCondition(challenge.Status.Conditions, "Deleting").Reason)
				}
				return cl.SubResource(subresource).Update(ctx, obj, opts...)
			},
		})
		f.reconcileChallenge()
		Expect(reasons).NotTo(ContainElement("CleanupPending"))
		// Once the conflict is gone, ordinary cleanup progress is reported again.
		Expect(f.client.Delete(ctx, pvc)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Deleting").Reason).To(Equal("CleanupPending"))
	})
	DescribeTable("leaves a same-snapshot PVC without restore provenance untouched",
		func(createClone bool) {
			f := newChallengeFixture()
			bundle := f.enableBundle()
			f.quiesce()
			cloneName, vmName, _ := challengeTeamNames(f.challenge, "a")
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: vmName + "-bundle", Namespace: f.challenge.Namespace}, Spec: *bundle.Spec.DeepCopy()}
			pvc.Spec.DataSource = &corev1.TypedLocalObjectReference{APIGroup: ptr.To("snapshot.storage.k8s.io"), Kind: "VolumeSnapshot", Name: "saved-bundle-volume"}
			if createClone {
				f.finishSnapshot()
			}
			Expect(f.client.Create(ctx, pvc)).To(Succeed())
			if !createClone {
				f.finishSnapshot()
				Expect(f.client.Get(ctx, types.NamespacedName{Name: cloneName, Namespace: f.challenge.Namespace}, &clonev1.VirtualMachineClone{})).To(MatchError(apierrors.IsNotFound, "clone absent"))
			}
			Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
			for range 12 {
				f.reconcileChallenge()
			}

			Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), &labv1alpha1.ProblemChallenge{})).To(MatchError(apierrors.IsNotFound, "challenge removed"))
			Expect(f.client.Get(ctx, client.ObjectKeyFromObject(pvc), pvc)).To(Succeed())
			Expect(pvc.OwnerReferences).To(BeEmpty())
		},
		Entry("before Clone creation", false),
		Entry("after Clone creation", true),
	)

	It("records an Event on a PVC left in place during cleanup", func() {
		f := newChallengeFixture()
		recorder := events.NewFakeRecorder(100)
		f.reconciler.Recorder = recorder
		bundle := f.enableBundle()
		f.quiesce()
		_, vmName, _ := challengeTeamNames(f.challenge, "a")
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: vmName + "-bundle", Namespace: f.challenge.Namespace}, Spec: *bundle.Spec.DeepCopy()}
		Expect(f.client.Create(ctx, pvc)).To(Succeed())
		f.finishSnapshot()

		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for range 12 {
			f.reconcileChallenge()
		}

		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), &labv1alpha1.ProblemChallenge{})).To(MatchError(apierrors.IsNotFound, "challenge removed"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(pvc), pvc)).To(Succeed())
		var recorded []string
		for len(recorder.Events) > 0 {
			recorded = append(recorded, <-recorder.Events)
		}
		Expect(recorded).To(ContainElement("Warning CleanupSkipped ProblemChallenge round did not delete this PersistentVolumeClaim because it could not prove the Challenge created it"))
	})
	It("replaces a resolved conflict reason when cleanup stops on a temporary error", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.bootTeams()
		a := f.challenge.Status.Teams[0]
		pvc := &corev1.PersistentVolumeClaim{}
		key := types.NamespacedName{Name: a.BundlePVCRef.Name, Namespace: f.challenge.Namespace}
		Expect(f.client.Get(ctx, key, pvc)).To(Succeed())
		Expect(f.client.Delete(ctx, pvc)).To(Succeed())
		pvc.ResourceVersion = ""
		pvc.OwnerReferences = nil
		pvc.Annotations = nil
		Expect(f.client.Create(ctx, pvc)).To(Succeed())
		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for range 4 {
			f.reconcileChallenge()
		}
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Deleting").Reason).To(Equal("ResourceConflict"))

		// The conflict is resolved, but the next pass stops on a temporary API error.
		Expect(f.client.Delete(ctx, pvc)).To(Succeed())
		failing := interceptor.NewClient(f.client.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.PodList); ok {
					return errors.New("temporary list failure")
				}
				return cl.List(ctx, list, opts...)
			},
		})
		f.reconciler.Client, f.reconciler.APIReader = failing, failing
		_, err := f.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.challenge)})
		Expect(err).To(MatchError("temporary list failure"))

		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), f.challenge)).To(Succeed())
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Deleting").Reason).To(Equal("CleanupRetrying"))
	})
	It("adopts restored team PVCs during cleanup after the snapshot content is gone", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.quiesce()
		f.finishSnapshot()
		vm := f.finishClone("a")
		Expect(f.challenge.Status.Teams[0].CloneRef).NotTo(BeNil())
		_, _, rootName := challengeTeamNames(f.challenge, "a")
		root := &corev1.PersistentVolumeClaim{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: rootName, Namespace: vm.Namespace}, root)).To(Succeed())
		Expect(root.OwnerReferences).To(BeEmpty())
		ref := f.challenge.Status.SnapshotRef
		Expect(f.client.Delete(ctx, &snapshotv1.VirtualMachineSnapshotContent{ObjectMeta: metav1.ObjectMeta{Name: ref.ContentRef.Name, Namespace: f.challenge.Namespace}})).To(Succeed())
		Expect(f.client.Delete(ctx, f.snapshot())).To(Succeed())

		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for range 12 {
			f.reconcileChallenge()
		}

		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), &labv1alpha1.ProblemChallenge{})).To(MatchError(apierrors.IsNotFound, "challenge removed"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(root), &corev1.PersistentVolumeClaim{})).To(MatchError(apierrors.IsNotFound, "root PVC removed"))
		Expect(f.client.Get(ctx, types.NamespacedName{Name: vm.Name + "-bundle", Namespace: vm.Namespace}, &corev1.PersistentVolumeClaim{})).To(MatchError(apierrors.IsNotFound, "bundle PVC removed"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(vm), &virtv1.VirtualMachine{})).To(MatchError(apierrors.IsNotFound, "team VM removed"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).To(BeNil())
	})
	It("captures bundle snapshot children during cleanup even if the root snapshot is already gone", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.bootTeams()
		root := &csiv1.VolumeSnapshot{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: "saved-volume", Namespace: "default"}, root)).To(Succeed())
		Expect(f.client.Delete(ctx, root)).To(Succeed())
		f.challenge.Status.SnapshotRef.BundleVolumeSnapshotRef = nil
		f.challenge.Status.SnapshotRef.BundleVolumeSnapshotContentRef = nil
		Expect(f.client.Status().Update(ctx, f.challenge)).To(Succeed())
		Expect(f.reconciler.captureDeletingSnapshot(ctx, f.challenge)).To(Succeed())
		Expect(f.challenge.Status.SnapshotRef.BundleVolumeSnapshotRef.Name).To(Equal("saved-bundle-volume"))
		Expect(f.challenge.Status.SnapshotRef.BundleVolumeSnapshotContentRef.Name).To(Equal("saved-bundle-storage"))
	})
	It("discovers a restored bundle PVC during cleanup when its status was not saved", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.bootTeams()
		team := &f.challenge.Status.Teams[0]
		bundle := &corev1.PersistentVolumeClaim{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: team.BundlePVCRef.Name, Namespace: "default"}, bundle)).To(Succeed())
		bundle.OwnerReferences = nil
		Expect(f.client.Update(ctx, bundle)).To(Succeed())
		team.BundlePVCRef = nil
		Expect(f.client.Status().Update(ctx, f.challenge)).To(Succeed())
		f.reconciler = &ProblemChallengeReconciler{Client: f.client, APIReader: f.client, Scheme: f.client.Scheme(), StartVM: f.start}
		_, err := f.reconciler.deleteTeamVMs(ctx, f.challenge)
		Expect(err).NotTo(HaveOccurred())
		Expect(f.challenge.Status.Teams[0].BundlePVCRef.UID).To(Equal(bundle.UID))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(bundle), bundle)).To(Succeed())
		Expect(ownedByChallenge(bundle, f.challenge)).To(BeTrue())
	})
	It("keeps the acquired lock when Problem deletion starts before Accepted status is saved", func() {
		f := newChallengeFixture()
		f.reconciler.APIReader = deletingAfterProblemLockReader{
			Reader:     f.client,
			problemKey: client.ObjectKeyFromObject(f.problem),
		}

		f.reconcileChallenge()

		Expect(apiMeta.IsStatusConditionTrue(f.challenge.Status.Conditions, "Accepted")).To(BeTrue())
		Expect(apiMeta.IsStatusConditionTrue(f.challenge.Status.Conditions, "Failed")).To(BeFalse())
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).NotTo(BeNil())
		Expect(f.problem.Status.ActiveChallenge.UID).To(Equal(f.challenge.UID))
	})

	DescribeTable("restores and verifies the saved PVC storage rather than the manager default",
		func(mode corev1.PersistentVolumeMode) {
			f := newChallengeFixture()
			pvc := &corev1.PersistentVolumeClaim{}
			Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.disk()), pvc)).To(Succeed())
			pvc.Spec.StorageClassName = ptr.To("saved-class")
			pvc.Spec.VolumeMode = &mode
			Expect(f.client.Update(ctx, pvc)).To(Succeed())
			f.problemFixture.reconciler.StorageClass = "unrelated-current-default"
			f.bootTeams()
			Expect(apiMeta.IsStatusConditionTrue(f.challenge.Status.Conditions, "Ready")).To(BeTrue())
			for _, team := range f.challenge.Status.Teams {
				Expect(f.client.Get(ctx, types.NamespacedName{Name: team.PVCRef.Name, Namespace: "default"}, pvc)).To(Succeed())
				Expect(*pvc.Spec.StorageClassName).To(Equal("saved-class"))
				Expect(*pvc.Spec.VolumeMode).To(Equal(mode))
			}
		},
		Entry("Filesystem", corev1.PersistentVolumeFilesystem),
		Entry("Block", corev1.PersistentVolumeBlock),
	)

	DescribeTable("rejects a restored PVC whose storage differs from the snapshot",
		func(change func(*corev1.PersistentVolumeClaimSpec)) {
			f := newChallengeFixture()
			f.quiesce()
			f.finishSnapshot()
			vm := f.finishClone("a")
			_, _, name := challengeTeamNames(f.challenge, "a")
			pvc := &corev1.PersistentVolumeClaim{}
			Expect(f.client.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, pvc)).To(Succeed())
			change(&pvc.Spec)
			Expect(f.client.Update(ctx, pvc)).To(Succeed())
			f.reconcileChallenge()
			Expect(f.starts[vm.Name]).To(BeZero())
			Expect(apiMeta.FindStatusCondition(f.challenge.Status.Teams[0].Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		},
		Entry("class", func(s *corev1.PersistentVolumeClaimSpec) { s.StorageClassName = ptr.To("wrong-class") }),
		Entry("mode", func(s *corev1.PersistentVolumeClaimSpec) { s.VolumeMode = ptr.To(corev1.PersistentVolumeBlock) }),
	)
	DescribeTable("preserves the saved memory policy in Manual team VMs",
		func(enabled bool, request string) {
			f := newChallengeFixture()
			f.problem.Spec.Machine.Memory = ptr.To(resource.MustParse("4Gi"))
			f.problem.Spec.Machine.MemoryBalloon = &labv1alpha1.ProblemMemoryBalloonSpec{Enabled: enabled}
			if enabled {
				f.problem.Spec.Machine.Memory = nil
				f.problem.Spec.Machine.MemoryBalloon.Min = ptr.To(resource.MustParse(request))
				f.problem.Spec.Machine.MemoryBalloon.Max = ptr.To(resource.MustParse("4Gi"))
			}
			Expect(f.client.Update(ctx, f.problem)).To(Succeed())
			f.reconcile()
			// テンプレートの変更後、作問VMのReadyを確認してからロックを取得する。
			f.reconcile()
			f.bootTeams()
			content := &snapshotv1.VirtualMachineSnapshotContent{}
			Expect(f.client.Get(ctx, types.NamespacedName{Name: f.challenge.Status.SnapshotRef.ContentRef.Name, Namespace: "default"}, content)).To(Succeed())
			domains := []virtv1.DomainSpec{content.Spec.Source.VirtualMachine.Spec.Template.Spec.Domain}
			for _, team := range f.challenge.Status.Teams {
				vm := &virtv1.VirtualMachine{}
				Expect(f.client.Get(ctx, types.NamespacedName{Name: team.VMRef.Name, Namespace: "default"}, vm)).To(Succeed())
				Expect(*vm.Spec.RunStrategy).To(Equal(virtv1.RunStrategyManual))
				domains = append(domains, vm.Spec.Template.Spec.Domain)
			}
			for _, domain := range domains {
				Expect(domain.Memory.Guest.Cmp(resource.MustParse("4Gi"))).To(BeZero())
				requested := domain.Resources.Requests[corev1.ResourceMemory]
				Expect(requested.Cmp(resource.MustParse(request))).To(BeZero())
				Expect(domain.Devices.AutoattachMemBalloon).To(HaveValue(Equal(enabled)))
			}
		},
		Entry("enabled with overcommit", true, "1Gi"),
		Entry("disabled with fixed memory", false, "4Gi"),
	)

	It("locks the source, saves one snapshot and starts independent Manual VMs only once", func() {
		f := newChallengeFixture()
		f.bootTeams()
		Expect(apiMeta.IsStatusConditionTrue(f.challenge.Status.Conditions, "Ready")).To(BeTrue())
		Expect(f.challenge.Status.SnapshotRef.ContentRef).NotTo(BeNil())
		Expect(f.challenge.Status.SnapshotRef.VolumeSnapshotContentRef).NotTo(BeNil())
		f.reconcile()
		Expect(f.problem.Status.ActiveChallenge.UID).To(Equal(f.challenge.UID))
		Expect(*f.vm().Spec.RunStrategy).To(Equal(virtv1.RunStrategyHalted))
		for _, team := range f.challenge.Status.Teams {
			vm := &virtv1.VirtualMachine{}
			Expect(f.client.Get(ctx, types.NamespacedName{Name: team.VMRef.Name, Namespace: "default"}, vm)).To(Succeed())
			Expect(*vm.Spec.RunStrategy).To(Equal(virtv1.RunStrategyManual))
			Expect(vm.Spec.Template.Spec.Domain.Devices.AutoattachPodInterface).To(HaveValue(BeFalse()))
			Expect(vm.Labels).NotTo(HaveKey(problemUIDLabel))
			pvc := &corev1.PersistentVolumeClaim{}
			Expect(f.client.Get(ctx, types.NamespacedName{Name: team.PVCRef.Name, Namespace: "default"}, pvc)).To(Succeed())
			Expect(ownedByChallenge(pvc, f.challenge)).To(BeTrue())
			Expect(metav1.GetControllerOf(pvc)).To(BeNil())
			Expect(f.starts[vm.Name]).To(Equal(1))
		}
		Expect(f.challenge.Status.Teams[0].PVCRef.UID).NotTo(Equal(f.challenge.Status.Teams[1].PVCRef.UID))
		f.reconciler = &ProblemChallengeReconciler{Client: f.client, APIReader: f.client, Scheme: f.client.Scheme(), StartVM: f.start}
		f.reconcileChallenge()
		for _, count := range f.starts {
			Expect(count).To(Equal(1))
		}
	})

	DescribeTable("starts team VMs with the nested KVM setting of the Problem", func(enabled bool, saved []virtv1.CPUFeature, policy string) {
		f := newChallengeFixture()
		f.problem.Spec.Machine.NestedVirtualization = enabled
		Expect(f.client.Update(ctx, f.problem)).To(Succeed())
		f.quiesce()
		vm := f.vm()
		vm.Spec.Template.Spec.Domain.CPU.Features = saved
		Expect(f.client.Update(ctx, vm)).To(Succeed())
		f.finishSnapshot()
		f.finishClone("a")
		f.finishClone("b")
		f.reconcileChallenge()
		f.reconcileChallenge()
		for _, id := range []string{"a", "b"} {
			Expect(f.teamVMI(id).Spec.Domain.CPU.Features).To(Equal([]virtv1.CPUFeature{{Name: "vmx", Policy: policy}}))
		}
	},
		Entry("disabled, snapshot without a vmx setting", false, nil, "disable"),
		Entry("disabled, snapshot disables vmx", false, []virtv1.CPUFeature{{Name: "vmx", Policy: "disable"}}, "disable"),
		Entry("disabled, snapshot requires vmx", false, []virtv1.CPUFeature{{Name: "vmx", Policy: "require"}}, "disable"),
		Entry("enabled, snapshot without a vmx setting", true, nil, "require"),
		Entry("enabled, snapshot requires vmx", true, []virtv1.CPUFeature{{Name: "vmx", Policy: "require"}}, "require"),
	)

	It("disables nested KVM on a team VM that an older controller adopted but did not start", func() {
		f := newChallengeFixture()
		f.quiesce()
		f.finishSnapshot()
		f.finishClone("a")
		f.finishClone("b")
		_, name, pvcName := challengeTeamNames(f.challenge, "a")
		key := types.NamespacedName{Name: pvcName, Namespace: f.challenge.Namespace}
		// A pending PVC lets the controller adopt the VM without starting it.
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(f.client.Get(ctx, key, pvc)).To(Succeed())
		pvc.Status.Phase = corev1.ClaimPending
		Expect(f.client.Status().Update(ctx, pvc)).To(Succeed())
		f.reconcileChallenge()
		Expect(f.starts[name]).To(BeZero())
		vm := &virtv1.VirtualMachine{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: name, Namespace: f.challenge.Namespace}, vm)).To(Succeed())
		Expect(ownedByChallenge(vm, f.challenge)).To(BeTrue())
		vm.Spec.Template.Spec.Domain.CPU.Features = nil
		Expect(f.client.Update(ctx, vm)).To(Succeed())
		Expect(f.client.Get(ctx, key, pvc)).To(Succeed())
		pvc.Status.Phase = corev1.ClaimBound
		Expect(f.client.Status().Update(ctx, pvc)).To(Succeed())
		f.reconcileChallenge()
		Expect(f.starts[name]).To(Equal(1))
		Expect(f.teamVMI("a").Spec.Domain.CPU.Features).To(Equal([]virtv1.CPUFeature{{Name: "vmx", Policy: "disable"}}))
	})

	It("does not resnapshot or restart team VMs when the author VM readiness is lost after deployment", func() {
		f := newChallengeFixture()
		f.bootTeams()
		vm := f.vm()
		vm.Status.Ready = false
		Expect(f.client.Status().Update(ctx, vm)).To(Succeed())
		f.reconcile()
		f.reconcileChallenge()
		Expect(apiMeta.IsStatusConditionTrue(f.challenge.Status.Conditions, "Ready")).To(BeTrue())
		for _, count := range f.starts {
			Expect(count).To(Equal(1))
		}
	})
	It("waits for both source VMI and launcher Pod to disappear before saving", func() {
		f := newChallengeFixture()
		vmi, pod := f.instanceAndPod()
		f.reconcileChallenge()
		f.reconcile()
		f.reconcileChallenge()
		Expect(apierrors.IsNotFound(f.client.Get(ctx, types.NamespacedName{Name: challengeSnapshotName(f.challenge), Namespace: "default"}, &snapshotv1.VirtualMachineSnapshot{}))).To(BeTrue())
		Expect(f.client.Delete(ctx, vmi)).To(Succeed())
		f.reconcile()
		f.reconcileChallenge()
		Expect(apierrors.IsNotFound(f.client.Get(ctx, types.NamespacedName{Name: challengeSnapshotName(f.challenge), Namespace: "default"}, &snapshotv1.VirtualMachineSnapshot{}))).To(BeTrue())
		Expect(f.client.Delete(ctx, pod)).To(Succeed())
		f.reconcile()
		f.reconcileChallenge()
		Expect(f.snapshot()).NotTo(BeNil())
	})
	It("permanently rejects a losing Challenge even after the winner releases the lock", func() {
		f := newChallengeFixture()
		f.reconcileChallenge()
		loser := f.challenge.DeepCopy()
		loser.Name = "loser"
		loser.ResourceVersion = ""
		loser.Status = labv1alpha1.ProblemChallengeStatus{}
		loser.Finalizers = nil
		Expect(f.client.Create(ctx, loser)).To(Succeed())
		request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(loser)}
		_, err := f.reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(f.client.Get(ctx, request.NamespacedName, loser)).To(Succeed())
		Expect(apiMeta.FindStatusCondition(loser.Status.Conditions, "Accepted").Reason).To(Equal("ProblemLocked"))
		f.reconcile()
		f.problem.Status.ActiveChallenge = nil
		Expect(f.client.Status().Update(ctx, f.problem)).To(Succeed())
		f.reconcile()
		_, err = f.reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).To(BeNil())
	})
	It("rejects a configuration-only snapshot that excludes the root disk", func() {
		f := newChallengeFixture()
		f.quiesce()
		f.finishSnapshot()
		s := f.snapshot()
		s.Status.SnapshotVolumes.IncludedVolumes = nil
		s.Status.SnapshotVolumes.ExcludedVolumes = []string{"root"}
		Expect(f.client.Status().Update(ctx, s)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.IsStatusConditionTrue(f.challenge.Status.Conditions, "Failed")).To(BeTrue())
		Expect(f.starts).To(BeEmpty())
		f.reconcile()
		Expect(f.problem.Status.ActiveChallenge).NotTo(BeNil())
	})
	It("never creates a replacement for a lost recorded snapshot", func() {
		f := newChallengeFixture()
		f.quiesce()
		Expect(f.client.Delete(ctx, f.snapshot())).To(Succeed())
		f.reconcileChallenge()
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Failed").Reason).To(Equal("SnapshotMissing"))
		Expect(f.starts).To(BeEmpty())
	})
	It("does not restart an initial VMI after it disappears, including after a controller restart", func() {
		f := newChallengeFixture()
		f.bootTeams()
		team := f.challenge.Status.Teams[0]
		vmi := &virtv1.VirtualMachineInstance{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: team.VMRef.Name, Namespace: "default"}, vmi)).To(Succeed())
		Expect(f.client.Delete(ctx, vmi)).To(Succeed())
		f.reconciler = &ProblemChallengeReconciler{Client: f.client, APIReader: f.client, Scheme: f.client.Scheme(), StartVM: f.start}
		f.reconcileChallenge()
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Teams[0].Conditions, "Failed").Reason).To(Equal("VMStopped"))
		Expect(f.starts[team.VMRef.Name]).To(Equal(1))
		Expect(apiMeta.IsStatusConditionTrue(f.challenge.Status.Conditions, "Ready")).To(BeFalse())
	})
	It("does not recreate a lost competition VM", func() {
		f := newChallengeFixture()
		f.bootTeams()
		team := f.challenge.Status.Teams[0]
		vm := &virtv1.VirtualMachine{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: team.VMRef.Name, Namespace: "default"}, vm)).To(Succeed())
		Expect(f.client.Delete(ctx, vm)).To(Succeed())
		f.reconcileChallenge()
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Teams[0].Conditions, "Failed").Reason).To(Equal("VMMissing"))
		Expect(apierrors.IsNotFound(f.client.Get(ctx, client.ObjectKeyFromObject(vm), vm))).To(BeTrue())
	})
	It("keeps a team failed after its node returns, without issuing another start", func() {
		f := newChallengeFixture()
		f.bootTeams()
		node := &corev1.Node{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: "worker"}, node)).To(Succeed())
		node.Status.Conditions[0].Status = corev1.ConditionUnknown
		Expect(f.client.Status().Update(ctx, node)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Teams[0].Conditions, "Failed").Reason).To(Equal("NodeUnavailable"))
		node.Status.Conditions[0].Status = corev1.ConditionTrue
		Expect(f.client.Status().Update(ctx, node)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.IsStatusConditionTrue(f.challenge.Status.Conditions, "Ready")).To(BeFalse())
		for _, count := range f.starts {
			Expect(count).To(Equal(1))
		}
	})
	It("does not resend an ambiguous first start request", func() {
		f := newChallengeFixture()
		f.quiesce()
		f.finishSnapshot()
		f.finishClone("a")
		f.finishClone("b")
		calls := 0
		f.reconciler.StartVM = func(context.Context, *virtv1.VirtualMachine) error {
			calls++
			return fmt.Errorf("connection lost after sending request")
		}
		f.reconcileChallenge()
		f.reconcileChallenge()
		Expect(calls).To(Equal(2))
		for _, team := range f.challenge.Status.Teams {
			Expect(apiMeta.FindStatusCondition(team.Conditions, "Failed").Reason).To(Equal("StartUnconfirmed"))
		}
	})
	It("does not adopt a replacement PVC with the same name", func() {
		f := newChallengeFixture()
		f.bootTeams()
		team := f.challenge.Status.Teams[0]
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: team.PVCRef.Name, Namespace: "default"}, pvc)).To(Succeed())
		Expect(f.client.Delete(ctx, pvc)).To(Succeed())
		pvc.ResourceVersion = ""
		pvc.UID = ""
		pvc.OwnerReferences = nil
		Expect(f.client.Create(ctx, pvc)).To(Succeed())
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Teams[0].Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(pvc), pvc)).To(Succeed())
		Expect(ownedByChallenge(pvc, f.challenge)).To(BeFalse())
	})
	It("holds the lock until VMIs, PVCs and CSI snapshot content finish cleanup", func() {
		f := newChallengeFixture()
		f.bootTeams()
		sourceUID := f.disk().UID
		storage := &csiv1.VolumeSnapshotContent{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: "saved-storage-content"}, storage)).To(Succeed())
		storage.Finalizers = []string{"test-backend-cleanup"}
		Expect(f.client.Update(ctx, storage)).To(Succeed())
		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for range 4 {
			f.reconcileChallenge()
		}
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).NotTo(BeNil())
		for _, team := range f.challenge.Status.Teams {
			vmi := &virtv1.VirtualMachineInstance{}
			if f.client.Get(ctx, types.NamespacedName{Name: team.VMRef.Name, Namespace: "default"}, vmi) == nil {
				Expect(f.client.Delete(ctx, vmi)).To(Succeed())
			}
		}
		for range 8 {
			f.reconcileChallenge()
		}
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).NotTo(BeNil())
		Expect(f.disk().UID).To(Equal(sourceUID))
		Expect(f.client.Get(ctx, types.NamespacedName{Name: storage.Name}, storage)).To(Succeed())
		Expect(storage.DeletionTimestamp.IsZero()).To(BeFalse())
		storage.Finalizers = nil
		Expect(f.client.Update(ctx, storage)).To(Succeed())
		f.reconcileChallenge()
		Expect(apierrors.IsNotFound(f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), &labv1alpha1.ProblemChallenge{}))).To(BeTrue())
		f.reconcile()
		Expect(f.problem.Status.ActiveChallenge).To(BeNil())
		Expect(*f.vm().Spec.RunStrategy).To(Equal(virtv1.RunStrategyAlways))
		Expect(f.disk().UID).To(Equal(sourceUID))
	})
	It("waits for restored team volumes to be released before deleting the saved snapshot", func() {
		f := newChallengeFixture()
		f.bootTeams()
		// PVCが消えた後もCSIドライバーがボリュームを削除している状態を、PVを残して再現する。
		for _, team := range f.challenge.Status.Teams {
			Expect(team.PVCRef).NotTo(BeNil())
			Expect(f.client.Create(ctx, &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pv-" + team.ID},
				Spec: corev1.PersistentVolumeSpec{
					Capacity:                      corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
					AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
					ClaimRef:                      &corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: f.challenge.Namespace, Name: team.PVCRef.Name, UID: team.PVCRef.UID},
					PersistentVolumeSource:        corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "csi.example.com", VolumeHandle: "volume-" + team.ID}},
				},
			})).To(Succeed())
		}
		// 別のnamespaceで同じUIDを持つPVは、このChallengeのボリュームではない。
		Expect(f.client.Create(ctx, &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-other"},
			Spec: corev1.PersistentVolumeSpec{
				Capacity:                      corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
				ClaimRef:                      &corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: "other", Name: "x", UID: f.challenge.Status.Teams[0].PVCRef.UID},
				PersistentVolumeSource:        corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "csi.example.com", VolumeHandle: "volume-other"}},
			},
		})).To(Succeed())
		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for range 4 {
			f.reconcileChallenge()
		}
		for _, team := range f.challenge.Status.Teams {
			vmi := &virtv1.VirtualMachineInstance{}
			if f.client.Get(ctx, types.NamespacedName{Name: team.VMRef.Name, Namespace: "default"}, vmi) == nil {
				Expect(f.client.Delete(ctx, vmi)).To(Succeed())
			}
		}
		for range 8 {
			f.reconcileChallenge()
		}
		for _, team := range f.challenge.Status.Teams {
			Expect(apierrors.IsNotFound(f.client.Get(ctx, types.NamespacedName{Name: team.PVCRef.Name, Namespace: "default"}, &corev1.PersistentVolumeClaim{}))).To(BeTrue())
		}
		Expect(f.snapshot().DeletionTimestamp.IsZero()).To(BeTrue())
		// 止まっている理由と、待っているPVが運営者に見える。
		deleting := apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Deleting")
		Expect(deleting.Reason).To(Equal("WaitingForVolumeRelease"))
		Expect(deleting.Message).To(HaveSuffix(": pv-a, pv-b"))
		// チームVMはゲストの終了を待たずに1回だけ止め、作問VMには触れない。
		for _, team := range f.challenge.Status.Teams {
			Expect(f.stops[team.VMRef.Name]).To(Equal(1))
		}
		Expect(f.stops).To(HaveLen(len(f.challenge.Status.Teams)))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).NotTo(BeNil())

		// PVを確認できない間は、消えたとみなしてSnapshotの削除やロックの解除へ進まない。
		healthy := f.client
		failing := interceptor.NewClient(healthy.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.PersistentVolumeList); ok {
					return errors.New("temporary volume list failure")
				}
				return cl.List(ctx, list, opts...)
			},
		})
		f.reconciler.Client, f.reconciler.APIReader = failing, failing
		_, err := f.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.challenge)})
		Expect(err).To(MatchError("temporary volume list failure"))
		Expect(f.snapshot().DeletionTimestamp.IsZero()).To(BeTrue())
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(f.problem), f.problem)).To(Succeed())
		Expect(f.problem.Status.ActiveChallenge).NotTo(BeNil())

		// managerが再起動しても、保存済みの参照から同じPVを待ち続ける。
		f.reconciler = &ProblemChallengeReconciler{Client: healthy, APIReader: healthy, Scheme: healthy.Scheme(), StartVM: f.start}
		f.reconcileChallenge()
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Deleting").Reason).To(Equal("WaitingForVolumeRelease"))
		Expect(f.snapshot().DeletionTimestamp.IsZero()).To(BeTrue())

		// Retainのボリュームは自動では消えないので、残っていても待たない。
		retained := &corev1.PersistentVolume{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: "pv-a"}, retained)).To(Succeed())
		retained.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
		Expect(f.client.Update(ctx, retained)).To(Succeed())
		f.reconcileChallenge()
		Expect(f.snapshot().DeletionTimestamp.IsZero()).To(BeTrue())
		Expect(f.client.Delete(ctx, &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-b"}})).To(Succeed())
		for range 8 {
			f.reconcileChallenge()
		}
		Expect(apierrors.IsNotFound(f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), &labv1alpha1.ProblemChallenge{}))).To(BeTrue())
		f.reconcile()
		Expect(f.problem.Status.ActiveChallenge).To(BeNil())
	})

	It("deletes team VMs even if they cannot be force stopped", func() {
		f := newChallengeFixture()
		f.bootTeams()
		attempts := 0
		f.reconciler.StopVM = func(context.Context, *virtv1.VirtualMachine) error {
			attempts++
			return errors.New("stop subresource unavailable")
		}
		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for range 4 {
			f.reconcileChallenge()
		}
		Expect(attempts).To(Equal(len(f.challenge.Status.Teams)))
		for _, team := range f.challenge.Status.Teams {
			Expect(f.client.Get(ctx, types.NamespacedName{Name: team.VMRef.Name, Namespace: "default"}, &virtv1.VirtualMachine{})).To(MatchError(apierrors.IsNotFound, "team VM removed"))
		}
	})
	It("does not force stop an unrelated VMI that occupies a team name", func() {
		f := newChallengeFixture()
		f.bootTeams()
		name := f.challenge.Status.Teams[0].VMRef.Name
		vmi := &virtv1.VirtualMachineInstance{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, vmi)).To(Succeed())
		vmi.OwnerReferences = nil
		Expect(f.client.Update(ctx, vmi)).To(Succeed())
		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for range 4 {
			f.reconcileChallenge()
		}
		Expect(f.stops).NotTo(HaveKey(name))
		Expect(f.client.Get(ctx, client.ObjectKeyFromObject(vmi), vmi)).To(Succeed())
		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Deleting").Reason).To(Equal("ResourceConflict"))
	})
	It("summarizes long lists of unreleased volumes", func() {
		Expect(volumeReleaseMessage([]string{"a", "b", "c", "d", "e"})).To(HaveSuffix(": a, b, c and 2 more"))
	})

	It("fails closed if the root PVC is replaced after the Challenge acquires the lock", func() {
		f := newChallengeFixture()
		f.reconcileChallenge()
		f.reconcile()
		original := &corev1.PersistentVolumeClaim{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: f.disk().Name, Namespace: f.problem.Namespace}, original)).To(Succeed())
		originalUID := original.UID
		Expect(originalUID).NotTo(BeEmpty())
		Expect(f.client.Delete(ctx, original)).To(Succeed())

		replacement := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: original.Name, Namespace: original.Namespace, OwnerReferences: original.OwnerReferences},
			Spec:       *original.Spec.DeepCopy(),
			Status:     *original.Status.DeepCopy(),
		}
		Expect(f.client.Create(ctx, replacement)).To(Succeed())
		Expect(replacement.UID).NotTo(Equal(originalUID))

		f.reconcileChallenge()

		Expect(apiMeta.FindStatusCondition(f.challenge.Status.Conditions, "Failed").Reason).To(Equal("ResourceConflict"))
		Expect(apierrors.IsNotFound(f.client.Get(ctx, types.NamespacedName{Name: challengeSnapshotName(f.challenge), Namespace: f.challenge.Namespace}, &snapshotv1.VirtualMachineSnapshot{}))).To(BeTrue())
		Expect(f.problem.Status.ActiveChallenge.UID).To(Equal(f.challenge.UID))
	})
	It("discovers restore-created resources during cleanup even if team refs were never saved", func() {
		f := newChallengeFixture()
		f.quiesce()
		f.finishSnapshot()
		f.finishClone("a")
		f.finishClone("b")
		f.challenge.Status.Teams = nil
		Expect(f.client.Status().Update(ctx, f.challenge)).To(Succeed())
		Expect(f.client.Delete(ctx, f.challenge)).To(Succeed())
		for range 12 {
			f.reconcileChallenge()
		}
		Expect(apierrors.IsNotFound(f.client.Get(ctx, client.ObjectKeyFromObject(f.challenge), &labv1alpha1.ProblemChallenge{}))).To(BeTrue())
		Expect(f.disk()).NotTo(BeNil())
	})
	It("maps indirect CSI events and source Problem changes to the correct Challenge", func() {
		f := newChallengeFixture()
		f.quiesce()
		f.finishSnapshot()
		storage := &csiv1.VolumeSnapshotContent{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: "saved-storage-content"}, storage)).To(Succeed())
		Expect(f.reconciler.childChanged(ctx, storage)).To(ContainElement(ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.challenge)}))
		Expect(f.reconciler.problemChanged(ctx, f.problem)).To(ContainElement(ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.challenge)}))
	})
	It("maps bundle cleanup events by recorded UID after their parents disappear", func() {
		f := newChallengeFixture()
		f.enableBundle()
		f.bootTeams()
		storage := &csiv1.VolumeSnapshotContent{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: "saved-bundle-storage"}, storage)).To(Succeed())
		volume := &csiv1.VolumeSnapshot{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: "saved-bundle-volume", Namespace: "default"}, volume)).To(Succeed())
		Expect(f.client.Delete(ctx, volume)).To(Succeed())
		f.reconciler = &ProblemChallengeReconciler{Client: f.client, APIReader: f.client, Scheme: f.client.Scheme(), StartVM: f.start}
		request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.challenge)}
		Expect(f.reconciler.childChanged(ctx, storage)).To(ContainElement(request))
		content := &snapshotv1.VirtualMachineSnapshotContent{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: f.challenge.Status.SnapshotRef.ContentRef.Name, Namespace: "default"}, content)).To(Succeed())
		Expect(f.client.Delete(ctx, content)).To(Succeed())
		Expect(f.reconciler.childChanged(ctx, volume)).To(ContainElement(request))
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(f.client.Get(ctx, types.NamespacedName{Name: f.challenge.Status.Teams[0].BundlePVCRef.Name, Namespace: "default"}, pvc)).To(Succeed())
		pvc.OwnerReferences = nil
		pvc.Labels = nil
		Expect(f.reconciler.childChanged(ctx, pvc)).To(ContainElement(request))
	})
})
