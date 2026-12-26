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
	"slices"
	"strings"
	"time"

	labv1alpha1 "github.com/ictsc/ictsc-kocto/api/v1alpha1"
	csiv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clonev1 "kubevirt.io/api/clone/v1beta1"
	virtv1 "kubevirt.io/api/core/v1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const csiSnapshotBeingDeletedAnnotation = "snapshot.storage.kubernetes.io/volumesnapshot-being-deleted"

// Clone/Restoreを先に止め、VM、ディスク、Snapshotの順で片付ける。全部消えるまで作問側のロックを保持する。
func (r *ProblemChallengeReconciler) deleteChallenge(ctx context.Context, c *labv1alpha1.ProblemChallenge) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(c, challengeCleanupFinalizer) {
		return ctrl.Result{}, nil
	}
	// Intermediate reference saves must preserve the last observed conflict.
	if !apiMeta.IsStatusConditionTrue(c.Status.Conditions, "Deleting") {
		setCleanupPending(c)
	}
	challengeCondition(c, "Ready", false, "Deleting", "The Challenge is being deleted")
	for _, spec := range c.Spec.Teams {
		found := false
		for _, team := range c.Status.Teams {
			if team.ID == spec.ID {
				found = true
			}
		}
		if !found {
			c.Status.Teams = append(c.Status.Teams, labv1alpha1.ProblemChallengeTeamStatus{ID: spec.ID})
		}
	}
	pending, err := r.deleteCloneProducers(ctx, c)
	if pending || err != nil {
		return r.cleanupResult(ctx, c, pending, err)
	}
	pending, err = r.deleteTeamVMs(ctx, c)
	if pending || err != nil {
		return r.cleanupResult(ctx, c, pending, err)
	}
	pending, err = r.deleteTeamPVCs(ctx, c)
	if pending || err != nil {
		return r.cleanupResult(ctx, c, pending, err)
	}
	volumes, err := r.unreleasedTeamVolumes(ctx, c)
	if err != nil {
		return r.cleanupResult(ctx, c, false, err)
	}
	if len(volumes) > 0 {
		// CSIドライバーの削除が進まないとここで止まるので、待っているPVを運営者に見せる。
		challengeCondition(c, "Deleting", true, "WaitingForVolumeRelease", volumeReleaseMessage(volumes))
		return ctrl.Result{RequeueAfter: 5 * time.Second}, r.saveChallenge(ctx, c)
	}
	if err := r.captureDeletingSnapshot(ctx, c); err != nil {
		return r.cleanupResult(ctx, c, false, err)
	}
	pending, err = r.deleteSavedSnapshot(ctx, c)
	if pending || err != nil {
		return r.cleanupResult(ctx, c, pending, err)
	}
	// Problemを読み直し、自分が持つロックだけを解除する。再作成された同名Problemや他Challengeには触れない。
	if source := c.Status.SourceProblem; source != nil {
		p := &labv1alpha1.Problem{}
		err := r.reader().Get(ctx, types.NamespacedName{Name: source.Name, Namespace: c.Namespace}, p)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		if err == nil && p.UID == source.UID && p.Status.ActiveChallenge != nil && p.Status.ActiveChallenge.UID == c.UID {
			p.Status.ActiveChallenge = nil
			if err := r.Status().Update(ctx, p); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(c), c); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	controllerutil.RemoveFinalizer(c, challengeCleanupFinalizer)
	return ctrl.Result{}, r.Update(ctx, c)
}

func (r *ProblemChallengeReconciler) cleanupResult(ctx context.Context, c *labv1alpha1.ProblemChallenge, pending bool, err error) (ctrl.Result, error) {
	if failure, ok := err.(*challengeResourceError); ok {
		challengeCondition(c, "Deleting", true, failure.reason, failure.message)
		return ctrl.Result{RequeueAfter: 5 * time.Second}, r.saveChallenge(ctx, c)
	}
	if err != nil {
		// 衝突の理由は途中の保存でも残している。衝突が解消した後に一時的なエラーで止まると、
		// 古い理由が表示され続けるので、再試行中であることに置き換える。
		if deleting := apiMeta.FindStatusCondition(c.Status.Conditions, "Deleting"); deleting != nil && deleting.Reason != "CleanupPending" && deleting.Reason != "CleanupRetrying" {
			challengeCondition(c, "Deleting", true, "CleanupRetrying", "Retrying cleanup after a temporary error")
			if saveErr := r.saveChallenge(ctx, c); saveErr != nil {
				log.FromContext(ctx).Error(saveErr, "Failed to save ProblemChallenge cleanup status")
			}
		}
		return ctrl.Result{}, err
	}
	result := ctrl.Result{}
	if pending {
		setCleanupPending(c)
		result.RequeueAfter = 5 * time.Second
	}
	return result, r.saveChallenge(ctx, c)
}

func setCleanupPending(c *labv1alpha1.ProblemChallenge) {
	challengeCondition(c, "Deleting", true, "CleanupPending", "Removing team resources before releasing the author lock")
}

// 由来を証明できず削除しなかったリソースを、そのリソース自身のEventで運営者に知らせる。
// 削除処理は再試行のたびに通るが、同じ内容のEventはEventSeriesにまとめられる。
func (r *ProblemChallengeReconciler) recordLeftResource(ctx context.Context, c *labv1alpha1.ProblemChallenge, object client.Object, kind string) {
	log.FromContext(ctx).Info("Left unproven resource during cleanup", "kind", kind, "name", object.GetName())
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(object, c, corev1.EventTypeWarning, "CleanupSkipped", "Cleanup",
		"ProblemChallenge %s did not delete this %s because it could not prove the Challenge created it", c.Name, kind)
}

// 親Snapshotを削除する前に、すでに作られた子のUIDを保存する。status保存前のクラッシュにも対応する。
func (r *ProblemChallengeReconciler) captureDeletingSnapshot(ctx context.Context, c *labv1alpha1.ProblemChallenge) error {
	s := &snapshotv1.VirtualMachineSnapshot{}
	err := r.reader().Get(ctx, types.NamespacedName{Name: challengeSnapshotName(c), Namespace: c.Namespace}, s)
	if apierrors.IsNotFound(err) {
		if c.Status.SnapshotRef == nil {
			return nil
		}
		// A recorded parent may already be gone. Recover its content by UID.
		s.Name, s.UID = c.Status.SnapshotRef.Name, c.Status.SnapshotRef.UID
	} else if err != nil {
		return err
	} else {
		if !ownedByChallenge(s, c) || (c.Status.SnapshotRef != nil && (c.Status.SnapshotRef.Name != s.Name || c.Status.SnapshotRef.UID != s.UID)) {
			return resourceFailure("ResourceConflict", "Do not delete another snapshot")
		}
		if c.Status.SnapshotRef == nil {
			c.Status.SnapshotRef = &labv1alpha1.ChallengeSnapshotReference{Name: s.Name, UID: s.UID}
		}
	}
	if c.Status.SourceProblem != nil {
		if _, _, err := r.recordSnapshotChildren(ctx, c, s, nil); err != nil {
			return err
		}
	}
	ref := c.Status.SnapshotRef
	if err := r.recoverCSIContent(ctx, c.Namespace, ref.VolumeSnapshotRef, &ref.VolumeSnapshotContentRef); err != nil {
		return err
	}
	if err := r.recoverCSIContent(ctx, c.Namespace, ref.BundleVolumeSnapshotRef, &ref.BundleVolumeSnapshotContentRef); err != nil {
		return err
	}
	for i := range ref.AdditionalDisks {
		disk := &ref.AdditionalDisks[i]
		if err := r.recoverCSIContent(ctx, c.Namespace, disk.VolumeSnapshotRef, &disk.VolumeSnapshotContentRef); err != nil {
			return err
		}
	}
	return r.saveChallenge(ctx, c)
}

// The VolumeSnapshot may have disappeared before it published its CSI binding.
func (r *ProblemChallengeReconciler) recoverCSIContent(ctx context.Context, namespace string, volumeRef *labv1alpha1.TeamResourceReference, storageRef **labv1alpha1.TeamResourceReference) error {
	if volumeRef == nil || *storageRef != nil {
		return nil
	}
	storage := &csiv1.VolumeSnapshotContent{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: dynamicCSIContentName(volumeRef.UID)}, storage); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !csiSnapshotBindingMatches(storage, namespace, volumeRef) {
		return resourceFailure("ResourceConflict", "Do not delete unrelated CSI snapshot content")
	}
	*storageRef = resourceRef(storage)
	return nil
}

// 生成処理が残る間は、復元先VM/PVCを削除しない。Cloneと内部Restoreの消失を確認してから次へ進む。
func (r *ProblemChallengeReconciler) deleteCloneProducers(ctx context.Context, c *labv1alpha1.ProblemChallenge) (bool, error) {
	pending := false
	for index := range c.Status.Teams {
		team := &c.Status.Teams[index]
		name, _, _ := challengeTeamNames(c, team.ID)
		clone := &clonev1.VirtualMachineClone{}
		err := r.reader().Get(ctx, types.NamespacedName{Name: name, Namespace: c.Namespace}, clone)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if team.CloneRef == nil && !ownedByChallenge(clone, c) {
			r.recordLeftResource(ctx, c, clone, "VirtualMachineClone")
			continue
		}
		if !ownedByChallenge(clone, c) || (team.CloneRef != nil && team.CloneRef.UID != clone.UID) {
			return false, resourceFailure("ResourceConflict", "Do not delete another clone")
		}
		team.CloneRef = resourceRef(clone)
		if err := r.saveChallenge(ctx, c); err != nil {
			return false, err
		}
		if clone.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, clone, client.PropagationPolicy(metav1.DeletePropagationForeground), client.Preconditions{UID: &clone.UID}); err != nil {
				return false, client.IgnoreNotFound(err)
			}
		}
		pending = true
	}
	restores := &snapshotv1.VirtualMachineRestoreList{}
	if err := r.reader().List(ctx, restores, client.InNamespace(c.Namespace)); err != nil {
		return false, err
	}
	for index := range restores.Items {
		restore := &restores.Items[index]
		for _, team := range c.Status.Teams {
			_, vmName, _ := challengeTeamNames(c, team.ID)
			if restore.Spec.Target.Name != vmName {
				continue
			}
			if team.CloneRef == nil && team.VMRef == nil {
				r.recordLeftResource(ctx, c, restore, "VirtualMachineRestore")
				continue
			}
			if team.CloneRef == nil || !hasOwner(restore, "VirtualMachineClone", team.CloneRef.UID) || restore.Spec.VirtualMachineSnapshotName != challengeSnapshotName(c) {
				return false, resourceFailure("ResourceConflict", "An unrelated restore targets a team VM")
			}
			if restore.DeletionTimestamp.IsZero() {
				if err := r.Delete(ctx, restore, client.PropagationPolicy(metav1.DeletePropagationForeground), client.Preconditions{UID: &restore.UID}); err != nil {
					return false, client.IgnoreNotFound(err)
				}
			}
			pending = true
		}
	}
	return pending, nil
}

// status保存前に作られたVM/PVCも固定名で見つけ、由来を確認して参照を保存してから削除する。
func (r *ProblemChallengeReconciler) deleteTeamVMs(ctx context.Context, c *labv1alpha1.ProblemChallenge) (bool, error) {
	pending := false
	var conflict error
	for index := range c.Status.Teams {
		teamPending, err := r.deleteTeamVM(ctx, c, &c.Status.Teams[index])
		if err != nil {
			if _, ok := err.(*challengeResourceError); !ok {
				return false, err
			}
			if conflict == nil {
				conflict = err
			}
			continue
		}
		pending = pending || teamPending
	}
	if conflict != nil {
		return pending, conflict
	}
	pods := &corev1.PodList{}
	if err := r.reader().List(ctx, pods, client.InNamespace(c.Namespace), client.MatchingLabels{challengeUIDLabel: string(c.UID), virtv1.AppLabel: "virt-launcher"}); err != nil {
		return false, err
	}
	return pending || len(pods.Items) != 0, nil
}

func (r *ProblemChallengeReconciler) deleteTeamVM(ctx context.Context, c *labv1alpha1.ProblemChallenge, team *labv1alpha1.ProblemChallengeTeamStatus) (bool, error) {
	_, name, pvcName := challengeTeamNames(c, team.ID)
	key := types.NamespacedName{Name: name, Namespace: c.Namespace}
	vm := &virtv1.VirtualMachine{}
	err := r.reader().Get(ctx, key, vm)
	vmExists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	if vmExists {
		if team.VMRef != nil && (team.VMRef.Name != name || team.VMRef.UID != vm.UID) {
			return false, resourceFailure("ResourceConflict", "Recorded team VM identity changed during cleanup")
		}
		if !ownedByChallenge(vm, c) && len(vm.OwnerReferences) == 0 && restoredByClone(vm, team.CloneRef) {
			if err := controllerutil.SetControllerReference(c, vm, r.Scheme); err != nil {
				return false, err
			}
			if err := r.Update(ctx, vm); err != nil {
				return false, err
			}
		}
		if ownedByChallenge(vm, c) {
			team.VMRef = resourceRef(vm)
		} else if team.VMRef != nil {
			return false, resourceFailure("ResourceConflict", "Do not delete another team VM")
		} else {
			r.recordLeftResource(ctx, c, vm, "VirtualMachine")
			vmExists = false
		}
	}
	if err := r.captureTeamDisk(ctx, c, team, pvcName, "root", &team.PVCRef); err != nil {
		return false, err
	}
	if c.Status.SourceProblem != nil && c.Status.SourceProblem.BundlePVCUID != "" {
		if err := r.captureTeamDisk(ctx, c, team, name+"-bundle", "bundle", &team.BundlePVCRef); err != nil {
			return false, err
		}
	}
	if err := r.saveChallenge(ctx, c); err != nil {
		return false, err
	}
	vmi := &virtv1.VirtualMachineInstance{}
	vmiErr := r.reader().Get(ctx, key, vmi)
	if client.IgnoreNotFound(vmiErr) != nil {
		return false, vmiErr
	}
	if vmExists && vm.DeletionTimestamp.IsZero() {
		// チームVMのディスクは削除後に残さないので、ゲストの正常終了を待たずに止める。
		// 停止APIは名前だけで対象を選ぶため、VMIがこのVMのものと確認できた場合だけ呼ぶ。
		// 止められなかった場合も、VMの削除による通常の停止に任せて先へ進む。
		if r.StopVM != nil && vmiErr == nil && hasOwner(vmi, "VirtualMachine", vm.UID) {
			if err := r.StopVM(ctx, vm); err != nil {
				log.FromContext(ctx).Info("Could not force stop team VirtualMachine", "name", vm.Name, "error", err.Error())
			}
		}
		if err := r.Delete(ctx, vm, client.PropagationPolicy(metav1.DeletePropagationForeground), client.Preconditions{UID: &vm.UID}); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	vmi = &virtv1.VirtualMachineInstance{}
	if err := r.reader().Get(ctx, key, vmi); err != nil {
		return vmExists, client.IgnoreNotFound(err)
	}
	if team.VMRef == nil {
		return vmExists, nil
	}
	if !hasOwner(vmi, "VirtualMachine", team.VMRef.UID) {
		return false, resourceFailure("ResourceConflict", "An unrelated VMI occupies the team name")
	}
	return true, nil
}

func (r *ProblemChallengeReconciler) captureTeamDisk(ctx context.Context, c *labv1alpha1.ProblemChallenge, team *labv1alpha1.ProblemChallengeTeamStatus, name, disk string, ref **labv1alpha1.TeamResourceReference) error {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: name, Namespace: c.Namespace}, pvc); err != nil {
		return client.IgnoreNotFound(err)
	}
	if *ref != nil && ((*ref).Name != name || (*ref).UID != pvc.UID) {
		return resourceFailure("ResourceConflict", "Recorded team PVC identity changed during cleanup")
	}
	if !ownedByChallenge(pvc, c) {
		if !pvcRestoredByClone(pvc, team.CloneRef) {
			if *ref != nil {
				return resourceFailure("ResourceConflict", "Cannot prove restored PVC ownership")
			}
			return nil
		}
		if err := r.adoptCleanupDisk(ctx, c, team, pvc, disk); err != nil {
			return err
		}
	}
	return rememberRef(ref, pvc)
}

func (r *ProblemChallengeReconciler) deleteTeamPVCs(ctx context.Context, c *labv1alpha1.ProblemChallenge) (bool, error) {
	pending := false
	for _, team := range c.Status.Teams {
		_, vmName, name := challengeTeamNames(c, team.ID)
		disks := []struct {
			name string
			ref  *labv1alpha1.TeamResourceReference
		}{{name, team.PVCRef}}
		if c.Status.SourceProblem != nil && c.Status.SourceProblem.BundlePVCUID != "" {
			disks = append(disks, struct {
				name string
				ref  *labv1alpha1.TeamResourceReference
			}{vmName + "-bundle", team.BundlePVCRef})
		}
		for _, disk := range disks {
			pvc := &corev1.PersistentVolumeClaim{}
			err := r.reader().Get(ctx, types.NamespacedName{Name: disk.name, Namespace: c.Namespace}, pvc)
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return false, err
			}
			if disk.ref == nil && !ownedByChallenge(pvc, c) {
				r.recordLeftResource(ctx, c, pvc, "PersistentVolumeClaim")
				continue
			}
			if disk.ref == nil || disk.ref.Name != pvc.Name || disk.ref.UID != pvc.UID || !ownedByChallenge(pvc, c) {
				return false, resourceFailure("ResourceConflict", "Cannot prove restored PVC ownership")
			}
			if pvc.DeletionTimestamp.IsZero() {
				if err := r.Delete(ctx, pvc, client.Preconditions{UID: &pvc.UID}); err != nil {
					return false, client.IgnoreNotFound(err)
				}
			}
			pending = true
		}
	}
	return pending, nil
}

// PVCが消えても、CSIドライバーは復元したボリュームをまだ削除している途中のことがある。
// ONTAPのFlexCloneなど、Snapshotを親に持つボリュームが残っている間はSnapshotを削除できず、
// csi-snapshotterの再試行間隔が延びて数分待たされるため、チームのPVが消えるまでSnapshotの削除を始めない。
// Retainのボリュームは自動では消えないので待たない。
func (r *ProblemChallengeReconciler) unreleasedTeamVolumes(ctx context.Context, c *labv1alpha1.ProblemChallenge) ([]string, error) {
	claims := map[types.UID]bool{}
	for _, team := range c.Status.Teams {
		for _, ref := range []*labv1alpha1.TeamResourceReference{team.PVCRef, team.BundlePVCRef} {
			if ref != nil {
				claims[ref.UID] = true
			}
		}
	}
	if len(claims) == 0 {
		return nil, nil
	}
	volumes := &corev1.PersistentVolumeList{}
	if err := r.reader().List(ctx, volumes); err != nil {
		return nil, err
	}
	var names []string
	for _, volume := range volumes.Items {
		claim := volume.Spec.ClaimRef
		if claim == nil || claim.Namespace != c.Namespace || !claims[claim.UID] {
			continue
		}
		if volume.Spec.PersistentVolumeReclaimPolicy == corev1.PersistentVolumeReclaimDelete {
			names = append(names, volume.Name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// チーム数が多いとPV名だけで長くなるので、先頭の数件と残りの件数を示す。
func volumeReleaseMessage(names []string) string {
	const shown = 3
	list := strings.Join(names[:min(len(names), shown)], ", ")
	if len(names) > shown {
		list += fmt.Sprintf(" and %d more", len(names)-shown)
	}
	return "Waiting for team PersistentVolumes to be deleted before removing the snapshot: " + list
}

// 親から子へ順に削除を確認する。CSI snapshot contentのfinalizerが消えるまで、ロックを解除しない。
func (r *ProblemChallengeReconciler) deleteSavedSnapshot(ctx context.Context, c *labv1alpha1.ProblemChallenge) (bool, error) {
	ref := c.Status.SnapshotRef
	if ref == nil {
		return false, nil
	}
	pairs := []labv1alpha1.ChallengeDiskSnapshotReference{
		{VolumeSnapshotRef: ref.VolumeSnapshotRef, VolumeSnapshotContentRef: ref.VolumeSnapshotContentRef},
		{VolumeSnapshotRef: ref.BundleVolumeSnapshotRef, VolumeSnapshotContentRef: ref.BundleVolumeSnapshotContentRef},
	}
	pairs = append(pairs, ref.AdditionalDisks...)
	// Set the policy before KubeVirt or the snapshot controller cascades the deletion.
	for _, pair := range pairs {
		if _, err := r.cleanupCSIContent(ctx, c, pair, false); err != nil {
			return false, err
		}
	}
	s := &snapshotv1.VirtualMachineSnapshot{}
	err := r.reader().Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: c.Namespace}, s)
	if err == nil {
		if s.UID != ref.UID || !ownedByChallenge(s, c) || s.Spec.DeletionPolicy == nil || *s.Spec.DeletionPolicy != snapshotv1.VirtualMachineSnapshotContentDelete {
			return false, resourceFailure("ResourceConflict", "Snapshot identity or deletion policy changed")
		}
		if s.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, s, client.Preconditions{UID: &s.UID}); err != nil {
				return false, client.IgnoreNotFound(err)
			}
		}
		return true, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}
	type snapshotChild struct {
		ref       *labv1alpha1.TeamResourceReference
		object    client.Object
		ownerKind string
		ownerUID  types.UID
		namespace string
	}
	objects := []snapshotChild{
		{ref.ContentRef, &snapshotv1.VirtualMachineSnapshotContent{}, "VirtualMachineSnapshot", ref.UID, c.Namespace},
	}
	if ref.ContentRef != nil {
		for _, pair := range pairs {
			objects = append(objects, snapshotChild{pair.VolumeSnapshotRef, &csiv1.VolumeSnapshot{}, "VirtualMachineSnapshotContent", ref.ContentRef.UID, c.Namespace})
		}
	}
	for _, entry := range objects {
		if entry.ref == nil {
			continue
		}
		err := r.reader().Get(ctx, types.NamespacedName{Name: entry.ref.Name, Namespace: entry.namespace}, entry.object)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		ownerMatches := hasOwner(entry.object, entry.ownerKind, entry.ownerUID)
		if content, ok := entry.object.(*snapshotv1.VirtualMachineSnapshotContent); ok {
			ownerMatches = content.Name == challengeSnapshotContentName(ref.UID) && content.Spec.VirtualMachineSnapshotName != nil && *content.Spec.VirtualMachineSnapshotName == ref.Name
		}
		if entry.object.GetUID() != entry.ref.UID || !ownerMatches {
			return false, resourceFailure("ResourceConflict", "Snapshot child identity changed during cleanup")
		}
		uid := entry.object.GetUID()
		if entry.object.GetDeletionTimestamp().IsZero() {
			if err := r.Delete(ctx, entry.object, client.Preconditions{UID: &uid}); err != nil {
				return false, client.IgnoreNotFound(err)
			}
		}
		return true, nil
	}
	pending := false
	for _, pair := range pairs {
		exists, err := r.cleanupCSIContent(ctx, c, pair, true)
		if err != nil {
			return false, err
		}
		pending = pending || exists
	}
	return pending, nil
}

func (r *ProblemChallengeReconciler) cleanupCSIContent(ctx context.Context, c *labv1alpha1.ProblemChallenge, pair labv1alpha1.ChallengeDiskSnapshotReference, remove bool) (bool, error) {
	storageRef, volumeRef := pair.VolumeSnapshotContentRef, pair.VolumeSnapshotRef
	if storageRef == nil {
		return false, nil
	}
	storage := &csiv1.VolumeSnapshotContent{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: storageRef.Name}, storage); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if volumeRef == nil || storage.UID != storageRef.UID || !csiSnapshotBindingMatches(storage, c.Namespace, volumeRef) {
		return false, resourceFailure("ResourceConflict", "Do not delete unrelated CSI snapshot content")
	}
	if storage.Spec.DeletionPolicy != csiv1.VolumeSnapshotContentDelete && storage.Spec.DeletionPolicy != csiv1.VolumeSnapshotContentRetain {
		return false, resourceFailure("ResourceConflict", "Unexpected CSI snapshot deletion policy")
	}
	// If the VolumeSnapshot has already disappeared, its controller can no
	// longer mark this bound content for deletion by the CSI sidecar.
	markOrphan := remove && storage.Annotations[csiSnapshotBeingDeletedAnnotation] == ""
	if storage.Spec.DeletionPolicy == csiv1.VolumeSnapshotContentRetain || markOrphan {
		patch := client.MergeFromWithOptions(storage.DeepCopy(), client.MergeFromWithOptimisticLock{})
		storage.Spec.DeletionPolicy = csiv1.VolumeSnapshotContentDelete
		if markOrphan {
			metav1.SetMetaDataAnnotation(&storage.ObjectMeta, csiSnapshotBeingDeletedAnnotation, "yes")
		}
		if err := r.Patch(ctx, storage, patch); err != nil {
			return false, client.IgnoreNotFound(err)
		}
	}
	if remove && storage.DeletionTimestamp.IsZero() {
		preconditions := client.Preconditions{UID: &storage.UID, ResourceVersion: &storage.ResourceVersion}
		if err := r.Delete(ctx, storage, preconditions); err != nil {
			return false, client.IgnoreNotFound(err)
		}
	}
	return true, nil
}
