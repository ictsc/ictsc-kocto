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

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	virtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	labv1alpha1 "github.com/ictsc/ictsc-kocto/api/v1alpha1"
	"github.com/ictsc/ictsc-kocto/internal/accessnet"
)

// ProblemReconcilerは、同じ永続ディスクで作問VMの稼働と復旧を管理する。
// VMの再作成を許可するのは未ロック時だけで、ノード障害を理由にロックを解除しない。
// 別ノードへの復旧には、Kubernetes/KubeVirt/controllerとストレージの可用性が別途必要。
type ProblemReconciler struct {
	Access accessnet.Config
	client.Client
	// APIReaderはキャッシュを通さずに読むためのClient、SchemeはAPI型とownerReferenceの対応に使う。
	APIReader client.Reader
	Scheme    *runtime.Scheme
	// StorageClassはstorageを省略したProblemの初回取り込みにだけ使う互換用の既定値。
	StorageClass            string
	BundleBuilderImage      string
	BundleBuilderPullSecret string
	BundleSourceSecret      string
}

// 以下のマーカーから、controllerが各リソースを操作するためのRBACを生成する。
// +kubebuilder:rbac:groups=k8s.cni.cncf.io,resources=network-attachment-definitions,verbs=get;list;create;update
// +kubebuilder:rbac:groups=lab.icttoracon.net,resources=problems,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=lab.icttoracon.net,resources=problems/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=lab.icttoracon.net,resources=problems/finalizers,verbs=update
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachines,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachineinstances,verbs=get;list;watch
// +kubebuilder:rbac:groups=cdi.kubevirt.io,resources=datavolumes,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete

func (r *ProblemReconciler) reader() client.Reader {
	// 起動や所有関係の判断にはAPIReaderで最新の状態を読み、キャッシュの反映待ちを避ける。
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// Reconcileは通知されたProblemについて、実際の状態をspecが要求する状態へ近づける。
// 通常はディスク取り込み、VMの作成や設定変更、Readyの確認を順に進める。
// 取り込みや起動の完了をこの関数内で待たず、関連リソースの更新通知で続きを処理する。
func (r *ProblemReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// リクエストにはnamespaceと名前だけが入る。毎回最新のProblemを取得して判断する。
	problem := &labv1alpha1.Problem{}
	if err := r.reader().Get(ctx, req.NamespacedName, problem); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !problem.DeletionTimestamp.IsZero() {
		// DELETE要求を受けたProblemは起動処理へ進めず、子リソースの片付けへ回す。
		return r.deleteProblem(ctx, problem)
	}
	if !controllerutil.ContainsFinalizer(problem, problemCleanupFinalizer) {
		// 子リソースを作る前にfinalizerを付け、片付けが終わるまでProblemをAPI上に残す。
		controllerutil.AddFinalizer(problem, problemCleanupFinalizer)
		if err := r.Update(ctx, problem); err != nil {
			return ctrl.Result{}, err
		}
	}
	// UIDから決まる名前で既存VMを探す。同名でも別のProblemが所有するVMには触らない。
	vmName, diskName := problemResourceNames(problem)
	vm := &virtv1.VirtualMachine{}
	vmErr := r.reader().Get(ctx, types.NamespacedName{Namespace: problem.Namespace, Name: vmName}, vm)
	if vmErr != nil && !apierrors.IsNotFound(vmErr) {
		return ctrl.Result{}, vmErr
	}
	if vmErr == nil && !ownedByProblem(vm, problem) {
		return r.problemState(ctx, problem, "ResourceConflict", "VM name is occupied by another resource", false, false, nil, nil)
	}
	// ロック中はディスクの確認より先に停止する。ディスクが壊れていてもVMの停止は進める。
	if problem.Status.ActiveChallenge != nil {
		return r.haltLockedProblem(ctx, problem, vm, vmErr)
	}
	if problem.Spec.ProblemNumber != nil && !r.Access.Enabled() {
		return r.problemState(ctx, problem, "AccessNetworkDisabled", "problemNumber requires the manager to run with --access-bridge", false, false, nil, nil)
	}
	active := problem.Spec.ProblemNumber != nil
	generation := problem.Generation
	if active {
		if _, err := r.Access.Attach(int(*problem.Spec.ProblemNumber), r.Access.AuthorTeam, len(problem.Spec.Access)-1); err != nil {
			if err := r.resumeAuthorVM(ctx, vm, vmErr); err != nil {
				return ctrl.Result{}, err
			}
			return r.problemState(ctx, problem, "InvalidAccessNetwork", err.Error(), false, false, nil, nil)
		}
		user, err := problemNumberUser(ctx, r.reader(), problem)
		if err != nil {
			return ctrl.Result{}, err
		}
		if user != "" {
			if err := r.resumeAuthorVM(ctx, vm, vmErr); err != nil {
				return ctrl.Result{}, err
			}
			// NADは監視していないため、番号が空いたことを定期的に確かめる。
			result, err := r.problemState(ctx, problem, "ProblemNumberConflict", fmt.Sprintf("problemNumber %d is already used by %s", *problem.Spec.ProblemNumber, user), false, false, nil, nil)
			result.RequeueAfter = time.Minute
			return result, err
		}
	}
	// bundleなしのディスクは後から変換できないため、設定が足りないうちは何も作らない。
	if active && problem.Status.BundleRef == nil && r.BundleBuilderImage == "" {
		return r.problemState(ctx, problem, "AccessBundleRequired", "problemNumber requires the manager to run with --bundle-builder-image", false, false, nil, nil)
	}
	// Bundle builds are asynchronous; no VM is created before the writer finishes.
	if ready, result, err := r.ensureProblemBundle(ctx, problem, vmErr == nil); err != nil || !ready {
		return result, err
	}
	if active && problem.Status.BundleRef == nil {
		return r.problemState(ctx, problem, "AccessBundleRequired", "Access networks require a bundle", false, false, nil, nil)
	}
	// DataVolumeは初回取り込みをCDIへ依頼するリソースで、実際の作問データは対応するPVCに入る。
	dv := &cdiv1.DataVolume{}
	diskErr := r.reader().Get(ctx, types.NamespacedName{Namespace: problem.Namespace, Name: diskName}, dv)
	if apierrors.IsNotFound(diskErr) {
		if problem.Status.DiskRef != nil {
			// HAで復旧する対象は作問済みのディスク。喪失を初期イメージで埋め合わせない。
			return r.problemState(ctx, problem, "DiskMissing", "Author disk is missing; automatic reimport would discard author data", false, false, nil, nil)
		}
		// 初回でも、同名PVCがすでにあれば上書きしない。他者のPVCや残存ディスクを保護する。
		pvc := &corev1.PersistentVolumeClaim{}
		err := r.reader().Get(ctx, types.NamespacedName{Namespace: problem.Namespace, Name: diskName}, pvc)
		if err == nil {
			return r.problemState(ctx, problem, "ResourceConflict", "Root PVC name is already occupied", false, false, nil, nil)
		}
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		// 既定値が必要なのは初回だけ。既存ディスクの復旧/停止/削除にはmanager設定を使わない。
		storageClass := r.StorageClass
		if problem.Status.BundleRef != nil {
			storageClass = problem.Status.BundleRef.StorageClassName
		}
		if problem.Spec.Storage == nil && storageClass == "" {
			return r.problemState(ctx, problem, "StorageClassRequired", "Specify spec.storage or configure --storage-class before provisioning", false, false, nil, nil)
		}
		dv = problemDataVolume(problem, storageClass)
		// Problemを所有者にすることで、GCとOwnsによる変更通知の対象にする。
		if err := controllerutil.SetControllerReference(problem, dv, r.Scheme); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Create(ctx, dv); err != nil {
			return ctrl.Result{}, err
		}
	} else if diskErr != nil {
		return ctrl.Result{}, diskErr
	}
	// 名前に加えて所有者と記録済みUIDを照合し、差し替えられたDataVolumeを使わない。
	if !ownedByProblem(dv, problem) || (problem.Status.DiskRef != nil && problem.Status.DiskRef.UID != dv.UID) {
		return r.problemState(ctx, problem, "ResourceConflict", "DataVolume identity does not match the author disk", false, false, nil, nil)
	}
	// 取り込みの途中でもDataVolumeのUIDをstatusへ記録し、次回以降に同じディスクか判別できるようにする。
	diskRef := &labv1alpha1.ProblemDiskReference{DiskName: dv.Name, UID: dv.UID}
	if problem.Status.DiskRef != nil {
		diskRef.PVCUID = problem.Status.DiskRef.PVCUID
	}
	if !dv.DeletionTimestamp.IsZero() {
		return r.problemState(ctx, problem, "DiskDeleting", "Author disk is being deleted", false, false, nil, diskRef)
	}
	if dv.Status.Phase == cdiv1.Failed {
		return r.problemState(ctx, problem, "DiskImportFailed", "Initial disk import failed", false, false, nil, diskRef)
	}
	pvc := &corev1.PersistentVolumeClaim{}
	err := r.reader().Get(ctx, types.NamespacedName{Namespace: problem.Namespace, Name: diskName}, pvc)
	if apierrors.IsNotFound(err) {
		// 取り込み前のPVC未作成は待機できるが、Succeeded後のPVC消失はディスク喪失として扱う。
		reason := "DiskImportPending"
		if dv.Status.Phase == cdiv1.Succeeded {
			reason = "DiskMissing"
		}
		return r.problemState(ctx, problem, reason, "Waiting for the imported root PVC; do not recreate a completed import", false, false, nil, diskRef)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ownedByDataVolume(pvc, dv.UID) {
		return r.problemState(ctx, problem, "ResourceConflict", "Root PVC does not belong to the author DataVolume", false, false, nil, diskRef)
	}
	if diskRef.PVCUID != "" && diskRef.PVCUID != pvc.UID {
		return r.problemState(ctx, problem, "ResourceConflict", "Root PVC identity changed; do not use a replacement disk", false, false, nil, diskRef)
	}
	// 古いstatusにPVC UIDがない場合だけ、最初に確認できたPVCを記録する。
	diskRef.PVCUID = pvc.UID
	// 明示指定との不一致は変換や再作成で補わない。旧Problemは実際のPVCをそのまま使う。
	if storage := problem.Spec.Storage; storage != nil && (pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != storage.StorageClassName || pvcVolumeMode(pvc.Spec) != storage.VolumeMode) {
		return r.problemState(ctx, problem, "ResourceConflict", "Author PVC storage does not match the immutable Problem storage", false, false, nil, diskRef)
	}
	// CDIの取り込み完了とPVCの割り当てを両方確認するまで、VMにはディスクを接続しない。
	if dv.Status.Phase != cdiv1.Succeeded || pvc.Status.Phase != corev1.ClaimBound || !pvc.DeletionTimestamp.IsZero() {
		return r.problemState(ctx, problem, "DiskImportPending", "Waiting for CDI import completion and a bound PVC", false, false, nil, diskRef)
	}
	// ディスクを調べている間にChallengeがロックを取得する場合があるため、起動前にProblemを読み直す。
	if err := r.reader().Get(ctx, req.NamespacedName, problem); err != nil {
		return ctrl.Result{}, err
	}
	if problem.Status.ActiveChallenge != nil || !problem.DeletionTimestamp.IsZero() {
		// 更新後の状態で再判断するため、起動せずにもう一度Reconcileへ回す。
		return ctrl.Result{Requeue: true}, nil
	}
	if r.Access.Enabled() && generation != problem.Generation {
		return ctrl.Result{Requeue: true}, nil
	}
	desired := problemVirtualMachine(problem)
	var nadChanges []nadChange
	if active {
		owner := metav1.NewControllerRef(problem, labv1alpha1.GroupVersion.WithKind("Problem"))
		var err error
		nadChanges, err = planNADs(ctx, r.reader(), r.Access, nadTarget{problem, *owner, problemLabels(problem), vmName, r.Access.AuthorTeam})
		if err != nil {
			if failure, ok := err.(*challengeResourceError); ok {
				return r.problemState(ctx, problem, failure.reason, failure.message, false, false, nil, diskRef)
			}
			return ctrl.Result{}, err
		}
		setAccessNICs(desired, len(problem.Spec.Access), r.Access.AuthorNameservers, true)
	}
	if apierrors.IsNotFound(vmErr) {
		// VM自体を失っても、上で所有関係と取り込み完了を確認した既存PVCから再作成する。
		// VMI単体の障害処理と再起動はKubeVirtに委ね、ここでは強制削除しない。
		if err := controllerutil.SetControllerReference(problem, desired, r.Scheme); err != nil {
			return ctrl.Result{}, err
		}
		if err := applyNADs(ctx, r.Client, nadChanges); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Create(ctx, desired); err != nil {
			return ctrl.Result{}, err
		}
		ref := &labv1alpha1.ProblemVMReference{VMName: desired.Name, UID: desired.UID}
		return r.problemState(ctx, problem, "VMStarting", "Waiting for the author VM to become ready", false, false, ref, diskRef)
	}
	if !vm.DeletionTimestamp.IsZero() {
		// 古いVMの終了と削除を待つ。同じ名前で新しいVMを先に起動しない。
		return r.problemState(ctx, problem, "VMDeleting", "Waiting for author VM deletion before recreating it with the same disk", false, false, nil, diskRef)
	}
	if vm.Spec.Template == nil {
		return r.problemState(ctx, problem, "ResourceConflict", "Author VM has no instance template", false, false, nil, diskRef)
	}
	// 管理するroot PVC以外が接続されていたら、設定変更で上書きせず競合として報告する。
	if !problemVolumesMatch(problem, vm) {
		return r.problemState(ctx, problem, "ResourceConflict", "Author VM does not reference the managed root PVC", false, false, nil, diskRef)
	}
	ref := &labv1alpha1.ProblemVMReference{VMName: vm.Name, UID: vm.UID}
	// Minだけの変更やballoonの切り替えも停止を要する。KubeVirtの既定balloonは有効として比較する。
	// 他の補完済みデバイスやリソースは差分に含めない。
	domain := &vm.Spec.Template.Spec.Domain
	desiredDomain := &desired.Spec.Template.Spec.Domain
	requested := domain.Resources.Requests[corev1.ResourceMemory]
	desiredRequested := desiredDomain.Resources.Requests[corev1.ResourceMemory]
	balloonEnabled := domain.Devices.AutoattachMemBalloon == nil || *domain.Devices.AutoattachMemBalloon
	desiredBalloonEnabled := desiredDomain.Devices.AutoattachMemBalloon == nil || *desiredDomain.Devices.AutoattachMemBalloon
	// vmxの指定がない既存VMも設定変更の対象にする。判定では元のテンプレートを変えない。
	nestedKVMChanged := setNestedKVM(domain.DeepCopy(), problem.Spec.Machine.NestedVirtualization)
	resize := nestedKVMChanged || domain.CPU == nil || domain.CPU.Cores != desired.Spec.Template.Spec.Domain.CPU.Cores ||
		domain.Memory == nil || domain.Memory.Guest == nil || domain.Memory.Guest.Cmp(*desiredDomain.Memory.Guest) != 0 ||
		requested.Cmp(desiredRequested) != 0 || balloonEnabled != desiredBalloonEnabled
	// 停止前にNADを書き換えると、VMが使っているVLANと問題番号が空いたように見える。
	rewire := slices.ContainsFunc(nadChanges, func(c nadChange) bool { return c.reconfigure })
	halting := vm.Spec.RunStrategy != nil && *vm.Spec.RunStrategy == virtv1.RunStrategyHalted && vm.Spec.Running == nil
	if rewire && !halting && vm.Status.RunStrategy == "" {
		// KubeVirtが起動を記録する前に止めると、古いVLANでの起動が後から始まっても気づけない。
		result, err := r.problemState(ctx, problem, "VMStarting", "Waiting for KubeVirt to start the author VM before changing access networks", false, false, ref, diskRef)
		result.RequeueAfter = 5 * time.Second
		return result, err
	}
	if resize || rewire {
		// 設定変更は停止後に行う。起動中のVMIへ直接反映する処理ではない。
		stopped, stopErr := r.problemStopped(ctx, problem, vm)
		if stopErr != nil {
			return ctrl.Result{}, stopErr
		}
		// VMIが一時的にないだけなら、NADを書き換える間に古いVLANで起動することがある。
		// status.runStrategyは、KubeVirtが停止の指示を処理するとHaltedになる。一度も起動していなければ空のまま。
		if rewire && (!halting || (vm.Status.RunStrategy != "" && vm.Status.RunStrategy != virtv1.RunStrategyHalted)) {
			stopped = false
		}
		if !stopped {
			if !halting {
				halted := virtv1.RunStrategyHalted
				vm.Spec.RunStrategy = &halted
				vm.Spec.Running = nil
				if err := r.Update(ctx, vm); err != nil {
					return ctrl.Result{}, err
				}
			}
			result, stateErr := r.problemState(ctx, problem, "VMReconfiguring", "Stopping the author VM before changing CPU, memory or access networks", false, false, ref, diskRef)
			// VMIやPodの変更通知に加え、停止待ちを5秒ごとに確認する。
			result.RequeueAfter = 5 * time.Second
			return result, stateErr
		}
	}
	if resize {
		// VMIとPodが消えたので、VMの次回起動用テンプレートを更新する。root PVCは変更しない。
		if domain.CPU == nil {
			domain.CPU = &virtv1.CPU{}
		}
		domain.CPU.Cores = desired.Spec.Template.Spec.Domain.CPU.Cores
		setNestedKVM(domain, problem.Spec.Machine.NestedVirtualization)
		if domain.Memory == nil {
			domain.Memory = &virtv1.Memory{}
		}
		domain.Memory.Guest = desired.Spec.Template.Spec.Domain.Memory.Guest
		if domain.Resources.Requests == nil {
			domain.Resources.Requests = corev1.ResourceList{}
		}
		domain.Resources.Requests[corev1.ResourceMemory] = desiredRequested
		domain.Devices.AutoattachMemBalloon = desiredDomain.Devices.AutoattachMemBalloon
	}
	if err := applyNADs(ctx, r.Client, nadChanges); err != nil {
		return ctrl.Result{}, err
	}
	// 設定変更後やロック解除後はAlwaysへ戻し、既存PVCからの起動をKubeVirtへ依頼する。
	// runningとrunStrategyは併用できないため、古いrunning指定は外す。
	networkChanged := active && !accessMatches(vm, desired)
	if networkChanged {
		setAccessNICs(vm, len(problem.Spec.Access), r.Access.AuthorNameservers, true)
	}
	if resize || networkChanged || vm.Spec.RunStrategy == nil || *vm.Spec.RunStrategy != virtv1.RunStrategyAlways || vm.Spec.Running != nil {
		running := virtv1.RunStrategyAlways
		vm.Spec.RunStrategy = &running
		vm.Spec.Running = nil
		if err := r.Update(ctx, vm); err != nil {
			return ctrl.Result{}, err
		}
		return r.problemState(ctx, problem, "VMStarting", "Starting the author VM with the existing root disk", false, false, ref, diskRef)
	}
	// KubeVirtが現在のVM世代を確認したうえでReadyになったことを確認し、再起動前のReadyを使わない。
	ready := vm.Status.Ready && vm.Status.ObservedGeneration >= vm.Generation
	for _, condition := range vm.Status.Conditions {
		if condition.Type == virtv1.VirtualMachineReady {
			ready = ready && condition.Status == corev1.ConditionTrue
		}
	}
	reason, message := "VMStarting", "Waiting for the author VM to become ready"
	if ready {
		reason, message = "VMRunning", "Author VM is ready"
	}
	return r.problemState(ctx, problem, reason, message, ready, false, ref, diskRef)
}

// resumeAuthorVMは、番号の変更を続けられないときに、停止した作問VMを元のNADのまま起動し直す。
func (r *ProblemReconciler) resumeAuthorVM(ctx context.Context, vm *virtv1.VirtualMachine, vmErr error) error {
	if vmErr != nil || !vm.DeletionTimestamp.IsZero() || vm.Spec.RunStrategy == nil || *vm.Spec.RunStrategy != virtv1.RunStrategyHalted {
		return nil
	}
	running := virtv1.RunStrategyAlways
	vm.Spec.RunStrategy = &running
	return r.Update(ctx, vm)
}

// haltLockedProblemは、Challengeのロックが残る間、作問VMを停止した状態へ近づける。
// 停止完了はQuiescedで伝え、時間切れでもロック解除や独自の強制停止は行わない。
func (r *ProblemReconciler) haltLockedProblem(ctx context.Context, problem *labv1alpha1.Problem, vm *virtv1.VirtualMachine, vmErr error) (ctrl.Result, error) {
	if vmErr == nil {
		// Haltedへの更新は停止の依頼であり、VMIとPodが消えるまで停止完了とは扱わない。
		if vm.Spec.RunStrategy == nil || *vm.Spec.RunStrategy != virtv1.RunStrategyHalted || vm.Spec.Running != nil {
			halted := virtv1.RunStrategyHalted
			vm.Spec.RunStrategy = &halted
			vm.Spec.Running = nil
			if err := r.Update(ctx, vm); err != nil {
				return ctrl.Result{}, err
			}
		}
		stopped, err := r.problemStopped(ctx, problem, vm)
		if err != nil {
			return ctrl.Result{}, err
		}
		ref := &labv1alpha1.ProblemVMReference{VMName: vm.Name, UID: vm.UID}
		reason, message := "ChallengeLocked", "Author VM remains halted while the Challenge owns the lock"
		// LockedがTrueになった時刻から停止待ちの時間を測る。再調整のたびに開始時刻を戻さない。
		if condition := apiMeta.FindStatusCondition(problem.Status.Conditions, "Locked"); !stopped && condition != nil && condition.Status == metav1.ConditionTrue && time.Since(condition.LastTransitionTime.Time) >= 5*time.Minute {
			reason, message = "ShutdownTimeout", "Author VM did not stop within five minutes; keep the lock and do not force stop"
		}
		result, err := r.problemState(ctx, problem, reason, message, false, stopped, ref, nil)
		if !stopped && reason != "ShutdownTimeout" {
			result.RequeueAfter = 5 * time.Second
		}
		return result, err
	}
	// 保存処理中にVMが失われても再作成せず、Challengeへ異常を伝える状態として記録する。
	return r.problemState(ctx, problem, "VMMissing", "Locked author VM is missing; do not recreate it during snapshot processing", false, false, nil, nil)
}

// ownedByProblemは、controllerとして指定された所有者がこのProblem本人かをUIDで確認する。
func ownedByProblem(object client.Object, problem *labv1alpha1.Problem) bool {
	owner := metav1.GetControllerOf(object)
	return owner != nil && owner.UID == problem.UID && owner.Kind == "Problem" && owner.APIVersion == labv1alpha1.GroupVersion.String()
}

// ownedByDataVolumeは、PVCのownerReferencesが記録したDataVolumeのUIDを含むか確認する。
// DataVolumeが削除済みでも、保存したUIDから残存PVCの所有関係を確認できる。
func ownedByDataVolume(object client.Object, uid types.UID) bool {
	for _, owner := range object.GetOwnerReferences() {
		if owner.UID == uid && owner.Kind == "DataVolume" && owner.APIVersion == cdiv1.SchemeGroupVersion.String() {
			return true
		}
	}
	return false
}

// problemStoppedは、VMの実行を担うVMIとlauncher Podが両方消えたかを調べる。
func (r *ProblemReconciler) problemStopped(ctx context.Context, problem *labv1alpha1.Problem, vm *virtv1.VirtualMachine) (bool, error) {
	// ノードの応答停止やVMIのFailedだけでは停止完了にしない。VMIとPodの消失を待つ。
	// API上の消失は実際の停止を保証しないため、障害時に管理者や基盤が強制削除する場合は、
	// 旧VMの停止またはディスクへの書き込み遮断を確認してから行う必要がある。
	vmi := &virtv1.VirtualMachineInstance{}
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(vm), vmi)
	if err == nil {
		return false, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}
	// VMI削除後もlauncher Podがディスクを使っている場合があるため、ProblemのUIDでPodを探す。
	pods := &corev1.PodList{}
	if err := r.reader().List(ctx, pods, client.InNamespace(problem.Namespace), client.MatchingLabels{problemUIDLabel: string(problem.UID), virtv1.AppLabel: "virt-launcher"}); err != nil {
		return false, err
	}
	return len(pods.Items) == 0, nil
}

// problemStateは、観測したVMとディスクの参照、VMReady/Locked/QuiescedをProblemのstatusへ反映する。
func (r *ProblemReconciler) problemState(ctx context.Context, observed *labv1alpha1.Problem, reason, message string, ready, stopped bool, vmRef *labv1alpha1.ProblemVMReference, diskRef *labv1alpha1.ProblemDiskReference) (ctrl.Result, error) {
	// 最新statusを取り直し、Challengeが書いたactiveChallengeを残して参照とconditionsだけを更新する。
	// Status().UpdateのresourceVersion競合で並行更新を検出し、別の処理が取得したロックを消さない。
	current := &labv1alpha1.Problem{}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(observed), current); err != nil {
		return ctrl.Result{}, err
	}
	if current.UID != observed.UID || current.Generation != observed.Generation {
		// 別のProblemや変更前のspecについて観測した結果は書き込まず、再調整へ回す。
		return ctrl.Result{}, apierrors.NewConflict(labv1alpha1.GroupVersion.WithResource("problems").GroupResource(), current.Name, fmt.Errorf("problem changed during reconciliation"))
	}
	// nilの参照は既存値を残す。異常時や削除途中にもディスクの所有UIDを保持する。
	before := current.Status.DeepCopy()
	if vmRef != nil {
		current.Status.VMRef = vmRef
	}
	if diskRef != nil {
		current.Status.DiskRef = diskRef
	}

	if ref := current.Status.BundleRef; ref != nil {
		condition := metav1.Condition{Type: "BundleReady", Status: metav1.ConditionFalse, Reason: "BundleBuildPending", Message: "Waiting for the offline bundle builder", ObservedGeneration: current.Generation}
		if ref.Ready {
			condition.Status, condition.Reason, condition.Message = metav1.ConditionTrue, "BundleBuilt", "Bundle disk is ready; guest deployment is not observed"
		}
		if strings.HasPrefix(reason, "Bundle") || reason == "ResourceConflict" {
			condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, reason, message
		}
		apiMeta.SetStatusCondition(&current.Status.Conditions, condition)
	}
	locked := current.Status.ActiveChallenge != nil
	// 観測中にロックの有無が変わった場合、その観測結果ではReadyを更新しない。
	if locked != (observed.Status.ActiveChallenge != nil) {
		return ctrl.Result{Requeue: true}, nil
	}
	state := func(value bool) metav1.ConditionStatus {
		if value {
			return metav1.ConditionTrue
		}
		return metav1.ConditionFalse
	}
	// VMReadyは稼働状態、Lockedはロックの有無、Quiescedはロック中の停止完了を示す。
	// SetStatusConditionはtypeごとに条件を更新し、状態が変わったときに時刻を更新する。
	for _, condition := range []metav1.Condition{
		{Type: "VMReady", Status: state(ready), Reason: reason, Message: message, ObservedGeneration: current.Generation},
		{Type: "Locked", Status: state(locked), Reason: "Unlocked", Message: "No Challenge owns the lock", ObservedGeneration: current.Generation},
		{Type: "Quiesced", Status: state(stopped && locked), Reason: reason, Message: message, ObservedGeneration: current.Generation},
	} {
		if condition.Type == "Locked" && locked {
			condition.Reason, condition.Message = "ChallengeLocked", "A Challenge owns the author VM lock"
		}
		apiMeta.SetStatusCondition(&current.Status.Conditions, condition)
	}
	if equality.Semantic.DeepEqual(before, &current.Status) {
		// 同じstatusを繰り返し書かず、自分の更新通知だけでReconcileが回り続けることを避ける。
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, r.Status().Update(ctx, current)
}

// deleteProblemは、finalizerでProblemの削除を保留しながら、所有するVMとディスクを片付ける。
func (r *ProblemReconciler) deleteProblem(ctx context.Context, problem *labv1alpha1.Problem) (ctrl.Result, error) {
	// ロック中は作問ディスクを保持する。解除後にVM/VMI/Pod、DataVolume/PVCの順で片付け、
	// すべての削除を確認してからProblemのfinalizerを外す。削除時にも所有UIDを照合する。
	if !controllerutil.ContainsFinalizer(problem, problemCleanupFinalizer) {
		return ctrl.Result{}, nil
	}
	if problem.Status.ActiveChallenge != nil {
		// Challengeの保存や展開に使うディスクを残し、作問VMの停止だけを進める。
		vmName, _ := problemResourceNames(problem)
		vm := &virtv1.VirtualMachine{}
		err := r.reader().Get(ctx, types.NamespacedName{Namespace: problem.Namespace, Name: vmName}, vm)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		if err == nil && !ownedByProblem(vm, problem) {
			return r.problemState(ctx, problem, "ResourceConflict", "Do not change another owner's VM", false, false, nil, nil)
		}
		return r.haltLockedProblem(ctx, problem, vm, err)
	}
	vmName, diskName := problemResourceNames(problem)
	vm := &virtv1.VirtualMachine{}
	err := r.reader().Get(ctx, types.NamespacedName{Namespace: problem.Namespace, Name: vmName}, vm)
	if err == nil {
		if !ownedByProblem(vm, problem) {
			return r.problemState(ctx, problem, "ResourceConflict", "Do not delete another owner's VM", false, false, nil, nil)
		}
		if vm.DeletionTimestamp.IsZero() {
			// Foregroundで子VMIの削除を待たせ、UID指定で読み取り後に差し替わったVMの削除を防ぐ。
			if err := r.Delete(ctx, vm, client.PropagationPolicy(metav1.DeletePropagationForeground), client.Preconditions{UID: &vm.UID}); err != nil {
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	// VMが消えた後も、VMIとPodが残っていないことを確認してからディスクを削除する。
	stopped, err := r.problemStopped(ctx, problem, &virtv1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: problem.Namespace}})
	if err != nil || !stopped {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, err
	}
	dv := &cdiv1.DataVolume{}
	err = r.reader().Get(ctx, types.NamespacedName{Namespace: problem.Namespace, Name: diskName}, dv)
	if err == nil {
		if !ownedByProblem(dv, problem) || (problem.Status.DiskRef != nil && problem.Status.DiskRef.UID != dv.UID) {
			return r.problemState(ctx, problem, "ResourceConflict", "Do not delete another owner's DataVolume", false, false, nil, nil)
		}
		// 古いstatusにPVC UIDがない場合は、DataVolumeを消す前に現PVCのUIDも記録する。
		pvc := &corev1.PersistentVolumeClaim{}
		pvcErr := r.reader().Get(ctx, types.NamespacedName{Namespace: problem.Namespace, Name: diskName}, pvc)
		if pvcErr != nil && !apierrors.IsNotFound(pvcErr) {
			return ctrl.Result{}, pvcErr
		}
		if pvcErr == nil && !ownedByDataVolume(pvc, dv.UID) {
			return r.problemState(ctx, problem, "ResourceConflict", "Cannot prove root PVC ownership", false, false, nil, nil)
		}
		if pvcErr == nil && problem.Status.DiskRef != nil && problem.Status.DiskRef.PVCUID != "" && problem.Status.DiskRef.PVCUID != pvc.UID {
			return r.problemState(ctx, problem, "ResourceConflict", "Root PVC identity changed; do not delete a replacement disk", false, false, nil, nil)
		}
		if problem.Status.DiskRef == nil || (problem.Status.DiskRef.PVCUID == "" && pvcErr == nil) {
			// DataVolume作成直後にcontrollerが落ちた場合も、DataVolume削除前にUIDを記録する。
			diskRef := &labv1alpha1.ProblemDiskReference{DiskName: dv.Name, UID: dv.UID}
			if pvcErr == nil {
				diskRef.PVCUID = pvc.UID
			}
			result, stateErr := r.problemState(ctx, problem, "CleanupPending", "Recording author disk identity before cleanup", false, false, nil,
				diskRef)
			result.RequeueAfter = 5 * time.Second
			return result, stateErr
		}
		if err := r.Delete(ctx, dv, client.Preconditions{UID: &dv.UID}); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	// DataVolumeの削除後にPVCが残った場合も、保存した所有UIDを照合して片付ける。
	pvc := &corev1.PersistentVolumeClaim{}
	err = r.reader().Get(ctx, types.NamespacedName{Namespace: problem.Namespace, Name: diskName}, pvc)
	if err == nil {
		if problem.Status.DiskRef == nil || !ownedByDataVolume(pvc, problem.Status.DiskRef.UID) {
			return r.problemState(ctx, problem, "ResourceConflict", "Cannot prove root PVC ownership", false, false, nil, nil)
		}
		if problem.Status.DiskRef.PVCUID != "" && problem.Status.DiskRef.PVCUID != pvc.UID {
			return r.problemState(ctx, problem, "ResourceConflict", "Root PVC identity changed; do not delete a replacement disk", false, false, nil, nil)
		}
		if problem.Status.DiskRef.PVCUID == "" {
			// 旧statusではPVC UIDがないため、残存PVCのUIDを削除前に一度だけ記録する。
			ref := problem.Status.DiskRef.DeepCopy()
			ref.PVCUID = pvc.UID
			result, stateErr := r.problemState(ctx, problem, "CleanupPending", "Recording root PVC identity before cleanup", false, false, nil, ref)
			result.RequeueAfter = 5 * time.Second
			return result, stateErr
		}
		if err := r.Delete(ctx, pvc, client.Preconditions{UID: &pvc.UID}); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if done, err := r.cleanupProblemBundle(ctx, problem); err != nil || !done {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, err
	}
	// 子リソースが消えた後にロックを再確認してから、Problem自身の削除を許可する。
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(problem), problem); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if problem.Status.ActiveChallenge != nil {
		return ctrl.Result{Requeue: true}, nil
	}
	controllerutil.RemoveFinalizer(problem, problemCleanupFinalizer)
	return ctrl.Result{}, r.Update(ctx, problem)
}

// problemEventsは、VMI/Pod/PVCの更新を、そのリソースを使うProblemの再調整リクエストへ変換する。
func (r *ProblemReconciler) problemEvents(ctx context.Context, object client.Object) []reconcile.Request {
	// VMIとlauncher PodにはVMテンプレートからProblemのUIDラベルが引き継がれる。
	uid := object.GetLabels()[problemUIDLabel]
	if uid == "" {
		// CDIが作ったPVCにはラベルがない場合があるので、ownerReferenceからDataVolumeをたどる。
		for _, owner := range object.GetOwnerReferences() {
			if owner.Kind == "DataVolume" {
				dv := &cdiv1.DataVolume{}
				if err := r.Get(ctx, types.NamespacedName{Namespace: object.GetNamespace(), Name: owner.Name}, dv); err == nil && owner.UID == dv.UID {
					uid = dv.Labels[problemUIDLabel]
				}
			}
		}
	}
	if uid == "" {
		return nil
	}
	// 同じnamespaceでUIDが一致するProblemだけを通知する。無関係なリソースの更新は無視する。
	problems := &labv1alpha1.ProblemList{}
	if err := r.List(ctx, problems, client.InNamespace(object.GetNamespace())); err != nil {
		return nil
	}
	for _, problem := range problems.Items {
		if string(problem.UID) == uid {
			return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(&problem)}}
		}
	}
	return nil
}

// SetupWithManagerは、Problemと関連リソースの監視をmanagerへ登録する。
func (r *ProblemReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// VMとDataVolumeはProblemの直接の子なのでOwnsで通知できる。
	// VMI/Pod/PVCは直接の子ではないため、WatchesとproblemEventsでProblemへ結び付ける。
	return ctrl.NewControllerManagedBy(mgr).
		For(&labv1alpha1.Problem{}).
		Owns(&virtv1.VirtualMachine{}).
		Owns(&cdiv1.DataVolume{}).
		Owns(&batchv1.Job{}).
		Watches(&virtv1.VirtualMachineInstance{}, handler.EnqueueRequestsFromMapFunc(r.problemEvents)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.problemEvents)).
		Watches(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(r.problemEvents)).
		Named("problem").Complete(r)
}
