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

package main

import (
	"crypto/tls"
	"flag"
	"os"
	"strings"

	// Azure/GCP/OIDCなどの認証プラグインを登録し、起動時に利用できるようにする。
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	csiv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clonev1 "kubevirt.io/api/clone/v1beta1"
	virtv1 "kubevirt.io/api/core/v1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	labv1alpha1 "github.com/ictsc/ictsc-kocto/api/v1alpha1"
	"github.com/ictsc/ictsc-kocto/internal/accessnet"
	"github.com/ictsc/ictsc-kocto/internal/controller"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	// Schemeへ型を登録し、ClientがProblem、KubeVirt、CDIのオブジェクトを読み書きできるようにする。
	// これはGoの型の登録であり、クラスタへCRDや各operatorを導入する処理ではない。
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(labv1alpha1.AddToScheme(scheme))
	utilruntime.Must(virtv1.AddToScheme(scheme))
	utilruntime.Must(cdiv1.AddToScheme(scheme))
	utilruntime.Must(clonev1.AddToScheme(scheme))
	utilruntime.Must(snapshotv1.AddToScheme(scheme))
	utilruntime.Must(csiv1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func bindAccessFlags(fs *flag.FlagSet, c *accessnet.Config) {
	fs.StringVar(&c.Bridge, "access-bridge", c.Bridge, "Node bridge for access networks (empty disables access)")
	fs.IntVar(&c.AuthorTeam, "access-author-team", c.AuthorTeam, "Author team number")
	fs.IntVar(&c.VLANBase, "access-vlan-base", c.VLANBase, "Access VLAN base")
	fs.IntVar(&c.VLANTeamStride, "access-vlan-team-stride", c.VLANTeamStride, "Access VLAN stride per team")
	fs.Func("access-author-nameservers", "Comma-separated author DNS servers (default 1.1.1.1)", func(s string) error { c.AuthorNameservers = strings.Split(s, ","); return nil })
	fs.Func("access-team-nameservers", "Comma-separated team DNS servers (empty uses gateway)", func(s string) error {
		c.TeamNameservers = nil
		if s != "" {
			c.TeamNameservers = strings.Split(s, ",")
		}
		return nil
	})
}

// nolint:gocyclo
func main() {
	access := accessnet.DefaultConfig()
	bindAccessFlags(flag.CommandLine, &access)
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var storageClass string
	var bundleBuilderImage string
	var bundleBuilderPullSecret string
	var bundleSourceSecret string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.StringVar(&storageClass, "storage-class", "", "Fallback StorageClass for Problems without spec.storage; initial disks use Filesystem/RWO. Explicit Problem storage supports Filesystem or Block with Immediate binding.")
	flag.StringVar(&bundleBuilderImage, "bundle-builder-image", "", "Enable offline bundle builds for new Problems using this trusted builder image (prefer @sha256 digest). Existing author disks are never converted.")
	flag.StringVar(&bundleBuilderPullSecret, "bundle-builder-pull-secret", "", "Optional builder image pull Secret name in each Problem namespace; the controller never copies credentials.")
	flag.StringVar(&bundleSourceSecret, "bundle-source-secret", "", "Optional GitHub App credentials Secret name in each Problem namespace, used to fetch private repositories; the controller never reads it.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	if err := access.Validate(); err != nil {
		setupLog.Error(err, "Invalid access network configuration")
		os.Exit(1)
	}

	// 既定ではHTTP/2を無効にし、Stream CancellationとRapid Resetの脆弱性を避ける。
	// 詳細は以下を参照する。
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Webhookで使うTLSの設定。
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// metricsの公開はconfig/default/kustomization.yamlで有効にし、以下でサーバーを設定する。
	// 設定項目の詳細は以下を参照する。
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.2/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProviderでmetricsへのアクセスを認証/認可する。
		// RBACはconfig/rbac/kustomization.yamlで設定する。詳細は以下を参照する。
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.2/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// 証明書を指定しない場合、controller-runtimeがmetrics用の自己署名証明書を生成する。
	// 本番では用途に合わせて証明書を用意する。
	//
	// cert-managerを使う場合は、以下の設定のコメントを外す。
	// config/default/kustomization.yamlの[METRICS-WITH-CERTS]でmetrics用の証明書を生成する。
	// config/prometheus/kustomization.yamlの[PROMETHEUS-WITH-CERTS]でTLSの検証を設定する。
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	// managerがClient、リソースの監視キャッシュ、controller、metrics、ヘルスチェックを管理する。
	// leader electionを有効にすると、同じLeaseを使うmanagerのうち1台だけがcontrollerを動かす。
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "73857c0e.icttoracon.net",
		// LeaderElectionReleaseOnCancelを有効にすると、manager終了時にLeaseを解放し、
		// 次のmanagerがLeaseDurationを待たずに引き継げる。
		// manager停止後に処理が残ると新旧の実行が重なるため、有効化する場合は
		// 停止後すぐにプロセスが終了することを確認する。
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	// 通常のClientは読み取りにキャッシュを使う。ロックや所有関係の判断用にAPIReaderも渡す。
	// SetupWithManagerでProblemとその子リソースの監視を登録する。
	if err := (&controller.ProblemReconciler{
		Access:                  access,
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Scheme:                  mgr.GetScheme(),
		StorageClass:            storageClass,
		BundleBuilderImage:      bundleBuilderImage,
		BundleBuilderPullSecret: bundleBuilderPullSecret,
		BundleSourceSecret:      bundleSourceSecret,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "problem")
		os.Exit(1)
	}
	if err := (&controller.ProblemChallengeReconciler{
		Access:    access,
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		Recorder:  mgr.GetEventRecorder("problemchallenge-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "problemchallenge")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	// ここでのhealthz/readyzはmanager自身の応答確認。作問VMの起動完了はProblemのVMReadyで示す。
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	// SIGINT/SIGTERMを受けたら停止するcontextでmanagerを起動し、監視とReconcileを開始する。
	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}
