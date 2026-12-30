# ictsc-kocto
// TODO(user): Add simple overview of use/purpose

## Description
// TODO(user): An in-depth paragraph about your project and overview of use

## Getting Started

### CRD開発で使うmakeターゲット

CRDやcontrollerの開発では、必要なターゲットだけを使います。

```sh
make manifests generate  # API定義からCRDとDeepCopyコードを生成
make test                # unit test
make lint                # lint
make run                 # 手元でcontrollerを起動
```

`dev-deploy`以外のbranchをpushすると、GitHub ActionsがimageとGitOps用マニフェストを生成し、Argo CDがクラスタへdeployします。Makefileにはクラスタへのdeploy操作を置いていません。実際の手順は「GitHub ActionsとArgo CDによる開発deploy」を参照してください。

DependabotとRenovateが作成したbranchのpushでは、このdeploy用workflowは実行しません。botのbranchがimageとしてpushされ`dev-deploy`が書き換わると、未レビューの依存更新が共有の開発クラスタへsyncされてしまうためです。レビュー済みの変更を`main`へmergeしたときは、これまでどおりdeployします。

### 依存関係の更新とPRの検証

Dependabotが`go.mod`の直接依存と間接依存、GitHub Actionsの依存を毎週確認し、更新PRを作成します。設定は`.github/dependabot.yml`にあります。通常の更新ではk8s.io系とcontroller-runtime、Ginkgo/Gomegaをそれぞれgroup化しています。

Pull requestではGitHub Actionsが`make lint`、`make test`、生成物の差分チェックを実行します（`.github/workflows/ci.yaml`）。DependabotのPRも同じ検証を通ります。CIが成功すると、`workflow_run`でCI完了を待つ`.github/workflows/dependabot-automerge.yaml`がDependabotのPRをsquash mergeします（Dependabotの`pull_request`では`GITHUB_TOKEN`がread-onlyになるため、CI側ではなく`workflow_run`側でmergeします）。

セキュリティ更新は、GoパッケージとGitHub Actionsのそれぞれで`security-updates`グループにまとめます。このグループは[セキュリティ更新だけを対象](https://docs.github.com/en/code-security/reference/supply-chain-security/dependabot-options-reference#groups)にしており、CIが成功すればk8s関連やmajorバージョンの更新も自動マージします。PRの作成者がDependabotであることと、CIで検証したコミットがPRの最新コミットであることを確認してから、グループ名を含むbranch名で判定します。ラベルやPRのタイトルは判定に使いません。

通常の更新では`hack/dependabot-automerge-gate.sh`が`go.mod`と`.github/workflows/`の差分から判定し、次の更新は人がレビューします。

- `k8s.io/*`と`sigs.k8s.io/*`の更新（controller-runtime、controller-tools、envtestのKubernetesバージョンが連動するため）
- majorバージョンの更新（Go moduleとGitHub Actionsの`uses:`の両方）

repository設定ではDependabot alerts、security updates、Allow auto-mergeを有効にしています。脆弱性が検出されるとセキュリティ更新のPRが作成されます。この設定を入れる前に作成された個別のPRには、通常の更新と同じ判定が適用されます。

Go本体は`gomod`のセキュリティ更新では更新されないため、Dockerfileの`golang`イメージをDependabotの更新対象にしています。同じGo系列のイメージのdigestを毎日確認し、CIが成功したら自動マージして開発用イメージを再ビルドします。CIとpublish用workflowでも`go.mod`に書かれたGo系列の最新パッチを使います。Goの系列を上げる場合は`go.mod`とDockerfileを合わせて変更してください。

`Makefile`のツールバージョン（`KUSTOMIZE_VERSION`、`CONTROLLER_TOOLS_VERSION`、`GOLANGCI_LINT_VERSION`）とE2Eのcert-managerバージョン（`test/utils/utils.go`）はDependabotの対象外なので、手動で更新します。

### Kind専用E2Eテスト

Talosの開発クラスタとは別に、DockerとKindを使う使い捨てクラスタで実行します。

```sh
make test-e2e
# Webhookを使わない現在の構成では省略可能
CERT_MANAGER_INSTALL_SKIP=true make test-e2e
```

既定のクラスタ名は`ictsc-kocto-test-e2e`です。`KIND_CLUSTER`を変更する場合も、末尾は`-e2e`にしてください。指定したクラスタはテスト成功・失敗にかかわらず削除するため、再利用したいクラスタを指定しないでください。既存クラスタの検出は名前の完全一致で行います。

クラスタ作成は一時kubeconfigを使い、テストも`kind get kubeconfig --name "$KIND_CLUSTER"`から作った専用kubeconfigだけを使います。普段のcurrent contextや`DEV_CONTEXT`には接続しません。E2Eはローカルイメージと一時マニフェストを使用し、GHCRへのpushやGitOps用のブランチ更新、ソースのイメージ設定の書き換えは行いません。

### Proxmox上のTalos開発環境

Proxmox上のVMID100を使う単一ノード環境です。Proxmox VEは9.2.20、CPUタイプは`host`、Talosは1.14.2、Kubernetesは1.36.5、KubeVirtは1.9.0です。VMID100には4 vCPU、8 GiBメモリ、32 GiBのシステムディスクを割り当てています。Kubernetesの単一ノード上でContainerDiskのVMを試す用途です。[Talos 1.14はKubernetes 1.36をサポート](https://docs.siderolabs.com/talos/v1.14/getting-started/support-matrix)し、[KubeVirt 1.9はKubernetes 1.36向け](https://github.com/kubevirt/sig-release/blob/main/releases/k8s-support-matrix.md)です。[TalosのProxmoxガイド](https://docs.siderolabs.com/talos/v1.14/platform-specific-installations/virtualized-platforms/proxmox)に従いCPUタイプを`host`にして、ホストCPU機能をゲストへ渡します。

この節のコマンドは、環境固有の値（ProxmoxホストのIPアドレス、TalosノードのIPアドレス、Proxmox用SSH鍵のパス）を`<...>`のプレースホルダで示します。実際の値は手元の環境やリポジトリ外の手順書を参照し、コマンド例の環境変数を自分の値に置き換えてから実行してください。

#### Talosの再構築

Kubernetes 1.36系のpatchは、実行時に`https://dl.k8s.io/release/stable-1.36.txt`で確認します。今回の構成では`v1.36.5`をcontrolplane／worker両方の設定に固定しました。Talos設定とProxmox VM設定はリポジトリ外へ、権限を制限して退避してください。

```sh
export TALOS_DIR="$HOME/talos-for-ictsc-kocto-test"
export TALOSCONFIG="$TALOS_DIR/talosconfig"
export PROXMOX_HOST="<ProxmoxホストのIPアドレス>"
export PROXMOX_SSH_KEY="$HOME/.ssh/<Proxmox用のSSH鍵>"
export TALOS_NODE_IP="<TalosノードのIPアドレス>"
export BACKUP_DIR="$HOME/ictsc-talos-backups/ictsc-kocto-test-$(date +%Y%m%d%H%M%S)"

umask 077
mkdir -p -m 700 "$BACKUP_DIR"
cp "$TALOS_DIR/controlplane.yaml" "$TALOS_DIR/worker.yaml" "$TALOSCONFIG" "$BACKUP_DIR/"
ssh -i "$PROXMOX_SSH_KEY" "root@$PROXMOX_HOST" 'qm config 100' > "$BACKUP_DIR/qm-100.conf"
chmod 600 "$BACKUP_DIR"/*
```

Talosの`STATE`と`EPHEMERAL`を初期化するとクラスタ状態が消えます。VMID100を停止してCPUタイプを`host`へ変更し、VMを起動した後、controlplane設定を適用してbootstrapします。

```sh
talosctl --talosconfig "$TALOSCONFIG" reset --nodes "$TALOS_NODE_IP" \
  --system-labels-to-wipe STATE --system-labels-to-wipe EPHEMERAL \
  --graceful=false --reboot=false --wait
ssh -i "$PROXMOX_SSH_KEY" "root@$PROXMOX_HOST" 'qm set 100 --cpu host && qm start 100'

talosctl version --insecure --nodes "$TALOS_NODE_IP"
talosctl apply-config --insecure --nodes "$TALOS_NODE_IP" --file "$TALOS_DIR/controlplane.yaml"
talosctl --talosconfig "$TALOSCONFIG" bootstrap --nodes "$TALOS_NODE_IP"
kubectl --context=admin@ictsc-kocto-test wait --for=condition=Ready \
  node/test-talos-kocto-cp1 --timeout=5m
```

CPU仮想化フラグとKVMデバイスを確認します。

```sh
talosctl --talosconfig "$TALOSCONFIG" read --nodes "$TALOS_NODE_IP" /proc/cpuinfo | rg -m 1 'vmx|svm'
talosctl --talosconfig "$TALOSCONFIG" list --nodes "$TALOS_NODE_IP" /dev | rg '^kvm$'
```

#### KubeVirtとテストVM

KubeVirt v1.9.0を導入し、Availableになるまで待ちます。

```sh
export DEV_CONTEXT=admin@ictsc-kocto-test
export KUBEVIRT_VERSION=v1.9.0

kubectl --context="$DEV_CONTEXT" apply -f "https://github.com/kubevirt/kubevirt/releases/download/$KUBEVIRT_VERSION/kubevirt-operator.yaml"
kubectl --context="$DEV_CONTEXT" apply -f "https://github.com/kubevirt/kubevirt/releases/download/$KUBEVIRT_VERSION/kubevirt-cr.yaml"
kubectl --context="$DEV_CONTEXT" wait --for=condition=Available kubevirt/kubevirt \
  --namespace=kubevirt --timeout=10m
```

macOS arm64用の`virtctl`を取得し、以下のテストVMマニフェストを`/tmp/kubevirt-smoke.yaml`へ保存して適用します。VMはContainerDiskとPodネットワークを使います。

```sh
mkdir -p "$HOME/.local/bin"
gh release download v1.9.0 --repo kubevirt/kubevirt \
  --pattern virtctl-v1.9.0-darwin-arm64 --dir "$HOME/.local/bin"
chmod 755 "$HOME/.local/bin/virtctl-v1.9.0-darwin-arm64"
printf '%s  %s\n' \
  8527cf7601a6d1a2fa3e8014bacacc9e7dd1a338bc572c74d3734360a344d116 \
  "$HOME/.local/bin/virtctl-v1.9.0-darwin-arm64" | shasum -a 256 -c -
kubectl --context="$DEV_CONTEXT" apply -f /tmp/kubevirt-smoke.yaml
kubectl --context="$DEV_CONTEXT" wait --for=jsonpath='{.status.phase}'=Running \
  vmi/kubevirt-smoke --namespace=default --timeout=5m
"$HOME/.local/bin/virtctl-v1.9.0-darwin-arm64" console kubevirt-smoke
```

シリアルコンソールは`Ctrl+]`で切断できます。

```yaml
apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: kubevirt-smoke
spec:
  runStrategy: Always
  template:
    metadata:
      labels:
        kubevirt.io/domain: kubevirt-smoke
    spec:
      domain:
        devices:
          disks:
            - name: containerdisk
              disk:
                bus: virtio
          interfaces:
            - name: default
              masquerade: {}
        resources:
          requests:
            memory: 256Mi
      networks:
        - name: default
          pod: {}
      volumes:
        - name: containerdisk
          containerDisk:
            image: quay.io/kubevirt/cirros-container-disk-demo:latest
```

テスト後はVMを削除します。

```sh
kubectl --context="$DEV_CONTEXT" delete vm kubevirt-smoke
```

#### GitHub ActionsとArgo CDによる開発deploy

`dev-deploy`以外のbranchへのpushでGitHub Actionsが`linux/amd64`イメージを作り、`ghcr.io/ictsc/ictsc-kocto:<commit SHA>`へpushします。Actionsは同じsource commitからCRDを生成し、image tagとpull Secretを設定したKubernetesマニフェストを`dev-deploy`branchへcommitします。Argo CDはそのbranchを監視し、変更をクラスタへ自動syncします。GitHub ActionsからクラスタAPIへの接続は不要です。[Argo CDの自動sync](https://argo-cd.readthedocs.io/en/stable/user-guide/auto_sync/) / [private repositoryの設定](https://argo-cd.readthedocs.io/en/stable/user-guide/private-repositories/)

`dev-deploy`branchはActionsが生成するため、直接編集しません。単一の開発クラスタを共有し、最後に成功したbranch pushの内容がdeployされます。CRDはクラスタ全体で共有するため、複数branchのschemaを同時には試しません。Argo CD Applicationは`config/argocd/ictsc-kocto-dev.yaml`で定義します。

Argo CD v3.5.3を導入します。GitHub Actionsが最初のpushを処理して`dev-deploy`branchを作成した後、Argo CDをbootstrapします。

```sh
export DEV_CONTEXT=admin@ictsc-kocto-test
kubectl --context="$DEV_CONTEXT" create namespace argocd --dry-run=client -o yaml \
  | kubectl --context="$DEV_CONTEXT" apply -f -
kubectl --context="$DEV_CONTEXT" apply --server-side --force-conflicts \
  --namespace=argocd \
  -f https://raw.githubusercontent.com/argoproj/argo-cd/v3.5.3/manifests/install.yaml
kubectl --context="$DEV_CONTEXT" wait --for=condition=Established \
  crd/applications.argoproj.io --timeout=5m
kubectl --context="$DEV_CONTEXT" rollout status deployment/argocd-server \
  --namespace=argocd --timeout=5m
```

private repositoryのread-only deploy keyを作成してGitHub repositoryに登録します。公開鍵はGitHubへ登録し、秘密鍵はArgo CD namespaceのSecretにだけ保存します。

```sh
export ARGOCD_REPO_KEY="$HOME/.ssh/ictsc-kocto-argocd-readonly"
ssh-keygen -t ed25519 -N '' -C 'argocd-ictsc-kocto-readonly' -f "$ARGOCD_REPO_KEY"
gh api repos/ictsc/ictsc-kocto/keys \
  --method POST \
  -f title=argocd-ictsc-kocto-readonly \
  -f key="$(cat "$ARGOCD_REPO_KEY.pub")" \
  -F read_only=true

DEV_CONTEXT="$DEV_CONTEXT" ARGOCD_REPO_SSH_KEY="$ARGOCD_REPO_KEY" \
  hack/configure-argocd-repo.sh
```

Argo CDのUIはport-forwardで開けます。

```sh
kubectl --context="$DEV_CONTEXT" port-forward --namespace=argocd \
  service/argocd-server 8080:443
```

その後`https://localhost:8080`へ接続します。initial admin passwordは次で取得できます。

```sh
kubectl --context="$DEV_CONTEXT" get secret argocd-initial-admin-secret \
  --namespace=argocd -o jsonpath='{.data.password}' | base64 --decode
```

branchへのpush後はActionsの成功とArgo CDのsyncを確認します。

```sh
gh run list --branch "$(git branch --show-current)"
kubectl --context="$DEV_CONTEXT" get application ictsc-kocto-dev --namespace=argocd
kubectl --context="$DEV_CONTEXT" get deployment ictsc-kocto-controller-manager \
  --namespace=ictsc-kocto-system
```

GHCR pull Secretには`read:packages`権限のあるトークンを使います。トークンはrepositoryやworkflow artifactへ保存しません。

```sh
export GHCR_TOKEN="$(gh auth token)"
DEV_CONTEXT="$DEV_CONTEXT" DEV_IMAGE_PULL_SECRET=ghcr-pull \
  hack/create-ghcr-pull-secret.sh
unset GHCR_TOKEN

kubectl --context="$DEV_CONTEXT" apply -f config/argocd/ictsc-kocto-dev.yaml
kubectl --context="$DEV_CONTEXT" get application ictsc-kocto-dev --namespace=argocd
```

CRDの登録とサンプルの受け付けを、変更を保存せずに確認できます。

```sh
kubectl --context="$DEV_CONTEXT" wait --for=condition=Established \
  crd/problems.lab.icttoracon.net crd/problemchallenges.lab.icttoracon.net --timeout=1m
kubectl --context="$DEV_CONTEXT" api-resources --api-group=lab.icttoracon.net
kubectl --context="$DEV_CONTEXT" apply --dry-run=server --namespace=default -k config/samples/
```

サンプルCRを実際に作成する場合は`kubectl --context="$DEV_CONTEXT" apply --namespace=default -k config/samples/`を使います。現状のcontrollerはVMを作成せず、ProblemのReady条件に`ProvisionerNotImplemented`を記録します。

ローカルでcontrollerを動かす場合は、次のように接続先を明示します。CRDがまだない場合はGitHub ActionsとArgo CDによるdeployの完了を待ってください。クラスタ側のcontrollerと同時起動すると両方が同じCRを処理するため、単独での動作確認には別の開発専用クラスタを使ってください。

```sh
DEV_CONTEXT="$DEV_CONTEXT" hack/dev-with-context.sh make run
```

#### ログ確認と片付け

controllerのログは`kubectl`で確認します。サンプルのProblemとProblemChallengeを削除するときも`kubectl`を使います。`kubevirt-smoke`は個別に削除してください。KubeVirtを含む環境全体を撤去するときは、KubeVirt CRを削除してからReleaseのoperatorマニフェストを削除します。

```sh
kubectl --context="$DEV_CONTEXT" logs --follow deployment/ictsc-kocto-controller-manager \
  --namespace=ictsc-kocto-system --container=manager
kubectl --context="$DEV_CONTEXT" delete --ignore-not-found --namespace=default -k config/samples
kubectl --context="$DEV_CONTEXT" delete kubevirt kubevirt --namespace=kubevirt --wait=true
kubectl --context="$DEV_CONTEXT" delete -f \
  https://github.com/kubevirt/kubevirt/releases/download/v1.9.0/kubevirt-operator.yaml
```

Proxmoxへの接続にはProxmox用のSSH鍵（環境変数`PROXMOX_SSH_KEY`）を使います。パスワード入力が求められた場合は入力せず、接続情報を確認してください。

## Contributing
// TODO(user): Add detailed information on how you would like others to contribute to this project

**NOTE:** Run `make help` for more information on all potential `make` targets

More information can be found via the [Kubebuilder Documentation](https://book.kubebuilder.io/introduction.html)

## License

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

### ProblemのオフラインContainerlab bundle

管理者が信頼済みbuilder imageを `--bundle-builder-image` へ指定すると、新規Problemの
`spec.source`をKubernetes Jobで取得・bundle化し、追加PVCとしてVMへ渡します。
共通Flatcarイメージは `machine.image.containerDisk`、問題データはbundleという分担です。
Flatcarはbundleをroot側へ取り込み、Containerlabを起動します。ゲストの外部ネットワーク接続は不要です。
サンプルは [lab_v1alpha1_problem_bundle.yaml](config/samples/lab_v1alpha1_problem_bundle.yaml) を使います。

bundleを作ってから作問VMを起動するまでの流れです。

```mermaid
flowchart TD
  P["Problem を作成<br/>spec.source: repository / commitHash / directory / topologyFile"]
  REF["status.bundleRef を記録<br/>sourceHash・builderImage・StorageClass"]
  PVC["bundle PVC<br/>Filesystem・RWO"]
  ROOT["root PVC<br/>machine.image.containerDisk の Flatcar を取り込み<br/>容量は machine.disk（14Gi 以上）"]

  subgraph JOB["bundle builder Job（--bundle-builder-image）"]
    G["Git から commit を取得<br/>GitHub HTTPS・40桁の SHA"]
    S["lab を組み立てる<br/>topology を /opt/kocto/lab/topology.clab.yml へ<br/>bind などの相対パスを補正"]
    Q["コンテナイメージ込みの<br/>bundle.qcow2 を作る"]
    R["raw に変換して<br/>PVC の disk.img に保存（6Gi まで）"]
    G --> S --> Q --> R
  end

  W["Job 完了・PVC Bound・<br/>writer Pod の解放を確認"]
  VM["作問 VM<br/>vda = root（読み書き）<br/>vdb = bundle（読み取り専用）"]

  P --> REF --> PVC --> G
  R --> W --> ROOT --> VM
```

VMの起動後、ゲストの中では次のように進みます。ラボのファイルとDockerのデータはroot側にあるため、
bundleが読み取り専用でもゲスト内の設定変更はできます。

```mermaid
flowchart LR
  B["vdb = bundle<br/>読み取り専用"]
  L["root の /opt/kocto/lab<br/>lab のファイル"]
  D["root の Docker<br/>コンテナイメージ"]
  C["kocto-clab<br/>Containerlab を起動"]
  N["問題のノード<br/>（コンテナ）"]

  B -- "kocto-bundle が取り込む" --> L
  B -- "kocto-bundle が取り込む" --> D
  L --> C
  D --> C
  C --> N
```

現在の入力条件は次のとおりです。

- GitHub HTTPSリポジトリと完全な小文字40桁のcommit SHAを指定します。非公開リポジトリには、後述のGitHub Appの設定が必要です。submodule、Git LFS、symlink、Ansibleは未対応です。
- 各ノードに公開レジストリのimageを明示します。digest参照（`image@sha256:...`）は、現在のDocker archive形式との組み合わせでは未対応なので拒否します。タグは可変のため、GitのSHAだけではイメージ内容の完全な再現性は保証しません。
- ゲストのruntimeはDockerです。`image-pull-policy`は省略、`IfNotPresent`、`Never`を使用します。`Always`とDocker以外のruntimeは、`defaults`・`kinds`・`groups`を含むいずれの定義でも拒否します。ノードで上書きされる定義も検査します。
- `directory`以下の関連ファイルを保持し、`topologyFile`をゲストの`/opt/kocto/lab/topology.clab.yml`へ配置します。`startup-config`・`license`・`binds`・`env-files`のローカル相対パスは、元のトポロジーの位置を基準に補正します。`directory`内に収まる`../`参照は利用できます。
- 作問VMとチームVMでは、既定で`vmx`を無効にし、VMの中でKVMを使えないようにします。vrnetlabなど、VMベースのノードを使う問題だけ`machine.nestedVirtualization: true`を指定してください。`vmx`に対応したノードだけに配置されます。VMベースのノードが使うCPUとメモリも`machine.cpu`と`machine.memory`に含めてください。
  - 切り替えると作問VMは再起動します。チームVMは初回起動時の`Problem`の値を使い、起動後は変わりません。
  - この設定がないcontrollerから更新すると、既存の作問VMは一度再起動します。起動済みのチームVMと、`ResourceConflict`や`problemNumber`の問題でcontrollerが更新できない作問VMには反映されません。
  - 物理ノードはIntelだけを想定しています。AMDの`svm`は無効にしません。
- ファイル参照の絶対パス・URL・環境変数・テンプレートは未対応です。`env-files`などの入力ファイルは存在する通常ファイルが必要です。`__clabNodeName__`等を使った動的なファイル参照や、配置後に生成されるファイルへのbindも対象外です。
- labは1Gi/10000ファイル、トポロジーは1Mi、生成ディスクは6Giまでです。rootは14Gi以上を指定し、Dockerへの展開と作問に必要な空き容量も確保してください。
- builder imageのpull Secretは、そのimageを取得するためのものです。問題用OCIイメージの認証情報をJobへ渡す機能はありません。

非公開リポジトリを使う場合は、専用のGitHub Appを作ります。権限はContentsの読み取りだけにし、問題のリポジトリにだけインストールしてください。次に、認証情報のSecretをProblemのnamespaceに作り、managerの`--bundle-source-secret=kocto-github-app`でSecret名を指定します。指定はこれ以降にbundleの生成を始めるProblemに反映されます。

```bash
kubectl --context="${DEV_CONTEXT:?}" create secret generic kocto-github-app \
  --namespace=default \
  --from-literal=githubAppID=123456 \
  --from-literal=githubAppInstallationID=12345678 \
  --from-file=githubAppPrivateKey=/path/to/private-key.pem \
  --dry-run=client -o yaml \
  | kubectl --context="${DEV_CONTEXT:?}" apply --server-side --force-conflicts -f -
```

- 秘密鍵のファイルはリポジトリの外に置き、Secretを作ったら消してください。
- 鍵を入れ替えるときは、新しい鍵で同じコマンドを実行し、bundleを生成できることを確かめてから、古い鍵をGitHubで削除します。漏れたときは先にGitHubで削除してください。
- `directory`以下のファイルは非公開リポジトリのものでもすべてチームVMのディスクに入ります。解答や採点基準を置かないでください。
- このnamespaceでProblemを作れる人は、Appをインストールしたリポジトリをすべて取得できます。
- Appがインストールされていないリポジトリは、認証なしで取得します。
- builderから`github.com`と`api.github.com`へHTTPSで接続できる必要があります。トークンの発行に時刻を使うので、ノードの時計も合わせてください。
- CRD、builder、managerの順に更新してください。古いbuilderは`--source-credentials`を受け付けません。
- Secretを先に作ってから`--bundle-source-secret`を付けてください。flagはすべてのnamespaceの新しいProblemに適用されるので、公開リポジトリだけを使うnamespaceにもSecretが必要です。
- Secretがないとbuilder Podは起動しません。Jobの制限時間(30分)はJobの開始からbundleの完成までが対象です。
- この機能を使い始めたら、managerを前のバージョンに戻さないでください。止めるときはバージョンを保ったままflagを外します。前のバージョンの間は`ResourceConflict`になり、新しいバージョンに戻すと直ります。ただし、その間にbuilderのJobが作られたProblemは、認証なしの取得に失敗して作り直しになることがあります。
- 開発クラスタには`main`以外のブランチのpushも反映されます。この機能を含まないブランチをpushするとmanagerが前のバージョンに戻るので、flagを付ける前に、作業中のブランチへこの変更を取り込んでください。

Job完了・PVC Bound・writer Podの解放後にVMを作成します。失敗したJobや欠落した記録済みPVCを
自動再生成せず、作問済みデータを保護します。既存Problemへの後付けとsource更新は対象外です。

bundle付きProblemのProblemChallengeは、作問VM停止後にrootとbundleの両方をSnapshotへ保存し、
チームごとに独立したPVCへ復元します。bundleディスクはゲストから読み取り専用です。
両ディスクに対応したCSI Snapshotとストレージ容量が必要です。ChallengeのReadyはVMの状態を示し、
ゲスト内のContainerlab展開や通信の成功までは保証しません。Challenge削除時はチームVM・PVCと
Snapshotの削除を確認してから作問側のロックを解除します。チームのPVが残っている間はSnapshotを削除せず、
`Deleting` conditionのreasonを `WaitingForVolumeRelease` にして、待っているPV名をmessageに示します。
長く続く場合は、そのPVのEventとCSIドライバーのログを確認してください。

```mermaid
flowchart TD
  A["作問 VM<br/>root + bundle"]
  SNAP["VirtualMachineSnapshot<br/>root と bundle の両方を保存"]
  T1["team-a<br/>root PVC + bundle PVC"]
  T2["team-b<br/>root PVC + bundle PVC"]
  TN["…"]
  V1["team-a の VM"]
  V2["team-b の VM"]
  DEL["Challenge を削除<br/>チーム VM を強制停止して削除 → PVC を削除<br/>→ PV の削除を待つ（Retain は待たない）→ Snapshot を削除"]
  BACK["ロックを外して<br/>作問 VM を再開"]

  A -- "ロックして停止" --> SNAP
  SNAP -- "チームごとに復元" --> T1
  SNAP --> T2
  SNAP --> TN
  T1 --> V1
  T2 --> V2
  V1 -.-> DEL
  V2 -.-> DEL
  DEL --> BACK
```

同じnamespaceの `offline-containerlab` を２チームへ展開する例です。`nodeSelector` は実際に
KubeVirt VMを配置できるNodeのラベルへ変更してください。作問VMはChallengeのロック中に停止し、
Challengeを削除してクリーンアップが完了した後に再開します。

```yaml
apiVersion: lab.icttoracon.net/v1alpha1
kind: ProblemChallenge
metadata:
  name: offline-containerlab-round
spec:
  problemRef:
    name: offline-containerlab
  placement:
    nodeSelector:
      kubevirt.io/schedulable: "true"
  teams:
    - id: team-a
    - id: team-b
```

`spec` は作成後に変更できません。チームVMの初回起動後にVMIが停止・消失した場合は、
競技中の状態を保護するため自動再起動しません。Challengeのconditionsと各チームのconditions、
Snapshot・Clone・PVC・VMの状態を確認してください。

Jobが再試行上限に達すると、Problemのconditionに `BundleBuildFailed` が表示されます。
JobとそのPodの状態・ログを確認し、原因を解消してください。記録済みのJobを削除しても
再生成されません。再ビルドするにはProblemを削除し、削除完了後にマニフェストから作り直します。
`bundleRef`の記録後は `spec.source` を変更できないため、sourceを修正する場合は再作成前に
マニフェストを編集してください。再作成されたProblemのUIDは元のものとは異なります。

**Problemの削除は関連するVMやディスクのクリーンアップを伴います。** 必要な作問データを
事前に退避し、削除対象と影響を確認してください。Challengeによるロック中は削除が完了するまで
待機します。

`BundleReady=True`はbundle準備、`VMReady=True`はVM起動を示します。ゲストのContainerlab展開や
各`exec`の成功を保証しません。現在のContainerlabでは`exec`失敗がdeployの終了コードへ伝播しない
場合があるため、`journalctl -b -u kocto-bundle -u kocto-clab`、コンテナの設定、実際の通信で確認します。
トポロジー全体の意味検証をbuilderが代行するものではありません。

Ceph RBD・KubeVirt・Flatcar上で、Alpine 2ノードの自動展開・通信・再起動後の復旧を確認しています。
任意のkindやネットワーク構成の動作を保証するものではありません。CIではraw/ext4・manifest・amd64と、
[異なる2イメージと共通env-filesのfixture](test/fixtures/offline-lab-multi/topologies/three-nodes.yml)も検査します。

### 参加者向けネットワーク

managerに`--access-bridge`を付けると、`problemNumber`を指定したProblemのノードへ、参加者が直接つなげるようになります。
koctoが`access`の1件ごとにNetworkAttachmentDefinitionとVMのNICを作り、bundleのトポロジーにノードへ渡すリンクを足します。
クラスタにはMultusと、指定した名前のブリッジが必要です。
問題VMのイメージは、`macvlan`のリンクに対応した版のkocto-clab-imageを使います。

```yaml
# Problem
spec:
  problemNumber: 10
  access:
    - {name: sv01, node: sv01, interface: eth1}
    - {name: sv02, node: sv02, interface: eth1}
---
# ProblemChallenge
spec:
  teams:
    - {id: team-001, teamNumber: 1}
```

| 値 | 決まり | 上の例 |
|---|---|---|
| VLAN ID | `1000 + teamNumber * 100 + problemNumber` | `1110`(作問VMは`3010`) |
| IPv4アドレス | `192.168.<problemNumber>.<accessの順番>/24` | `sv01`は`192.168.10.1`、`sv02`は`192.168.10.2` |
| ゲートウェイ | `192.168.<problemNumber>.254` | `192.168.10.254` |

チームごとに変わるのはVLAN IDだけです。`problemNumber`は1~99で、ほかのProblemと重ねられません。

`access`のインターフェースはノードの中でDHCPを使って設定します。IPv6は配らないので、使う場合はノードに固定で書きます。

```yaml
# /etc/netplan/10-lab.yaml
network:
  version: 2
  ethernets:
    eth1:
      dhcp4: true
      dhcp-identifier: mac
      accept-ra: false
```

- `access`に書いたインターフェースはトポロジーの`links`に書きません。管理用の`eth0`は指定できません。
- bundleを使うProblemだけが対象です。`problemNumber`の追加と削除はProblemの作成後にはできません。`access`はbundleの生成が始まると変更できません。
- `access`のインターフェースのMACアドレスは、`access`の順番からkoctoが決めます。全チームで同じです。
- 別のサブネットの参加者がノードにつなぐには、ゲートウェイで送信元NATが必要です。ノードのデフォルトルートは管理用の`eth0`が優先されるため、NATがないと返信が`eth0`に出ます。
- `problemNumber`の値は出題中でなければ変更できます。変更すると、作問VMは停止し、新しい番号で起動し直します。停止が終わるまで、元の番号はほかのProblemで使えません。
- `--access-bridge`、`--access-author-team`、`--access-vlan-base`、`--access-vlan-team-stride`のどれかの値を変えてmanagerを再起動すると、`problemNumber`を指定したProblemの作問VMも停止し、起動し直します。切り替えが終わるまで、作問VMどうしのVLANが重なり、通信が別の作問VMに届くことがあります。
- 作問VMにだけ、インターネットに出るNICが付きます。
- `--access-bridge`がないと、`problemNumber`を指定したProblemの準備は進みません。起動済みの作問VMは動いたままです。
- 出題を始めたときの設定はProblemChallengeの`status.accessNetwork`に残り、出題中は変わりません。flagの変更は次の出題から反映されます。
- 出題中は`--access-vlan-base`と`--access-vlan-team-stride`を変えないでください。変更の前に始めた出題と後に始めた出題で、VLANが重なることがあります。

| flag | 既定値 | 内容 |
|---|---|---|
| `--access-bridge` | なし | ノードのブリッジ名。指定すると有効になる |
| `--access-author-team` | `20` | 作問VMが使うチーム番号。参加チームには使えない |
| `--access-vlan-base` | `1000` | VLAN IDの式で最初に足す数 |
| `--access-vlan-team-stride` | `100` | VLAN IDの式でチーム番号に掛ける数 |
| `--access-author-nameservers` | `1.1.1.1` | 作問VMに配るDNSサーバー |
| `--access-team-nameservers` | 問題のゲートウェイ | チームVMに配るDNSサーバー |
