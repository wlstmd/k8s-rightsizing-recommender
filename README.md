# k8s-rightsizing-recommender

Kubernetes 워크로드의 CPU/메모리 `requests`·`limits`가 실제 사용 패턴과 맞는지 검사하고, 잘못됐으면 **바로 적용 가능한 패치까지** 만들어주는 도구입니다. 대시보드처럼 숫자만 보여주는 게 아니라 "무엇을 얼마로 바꿔야 하는지"까지 냅니다.

클러스터에 **CronJob**으로 배포해서 씁니다.

## 특징

- CloudWatch 대신 클러스터 안의 **metrics-server**를 직접 붙잡고 실사용량 샘플링
- p50/p95를 계산해 request/limit과 비교 → **바로 적용 가능한 패치**까지 생성
- 라이브 patch 대신 **GitOps 저장소에 PR을 자동으로 열 수 있음** (VPA는 못 하는 부분 - 아래 "GitOps로 쓰기" 참고)
- 이미지: `ghcr.io/wlstmd/k8s-rightsizing-recommender:latest` (공개)

---

## 문제의식

대부분의 팀이 requests/limits를 감으로 설정하고 그 뒤로 다시 안 봅니다. 그 결과:

- **과할당**: request는 큰데 실사용은 작음 → 클러스터 노드가 실제로는 여유가 있는데도 스케줄러는 "꽉 찼다"고 판단해 새 파드를 못 올림
- **부족**: limit에 실사용이 계속 붙어있음 → CPU 쓰로틀링으로 레이턴시가 튀거나, 메모리는 OOMKilled로 이어짐

## 아키텍처

![프로젝트 아키텍처](assets/architecture-1.svg)

---

## 사전 준비

- 이미 떠 있는 EKS 클러스터
- 로컬(또는 CI)에 `aws` CLI, `kubectl` 설치
- `aws eks update-kubeconfig --region <리전> --name <클러스터 이름>`으로 kubeconfig에 컨텍스트 추가 (IAM에 `eks:DescribeCluster` 권한 필요)
- 그 IAM 주체가 K8s RBAC에서 아래 리소스를 쓸 수 있어야 함
  - `deployments` - get / list / patch
  - `pods` - get / list
  - `metrics.k8s.io` - get

  EKS는 [access entry](https://docs.aws.amazon.com/eks/latest/userguide/access-entries.html) 또는 `aws-auth` ConfigMap으로 IAM을 RBAC에 매핑합니다.

---

## 1. metrics-server 확인

```bash
kubectl -n kube-system get deployment metrics-server
```

없다면 직접 설치:

```bash
kubectl apply -f https://github.com/kubernetes-sigs/metrics-server/releases/latest/download/components.yaml
kubectl -n kube-system rollout status deployment/metrics-server
```

---

## 2. CronJob 배포

아래의 명령어로 매니페스트를 바로 적용하면 됩니다 (이미 `ghcr.io/wlstmd/k8s-rightsizing-recommender:latest`를 가리키고 있음).

```bash
kubectl --context <EKS 컨텍스트> apply -f https://raw.githubusercontent.com/wlstmd/k8s-rightsizing-recommender/main/k8s/cronjob.yaml
```

이 매니페스트 하나에 다음이 모두 포함되어 있습니다:

- ServiceAccount / ClusterRole / ClusterRoleBinding
  (Deployment get/list/patch, Pod get/list, metrics.k8s.io get)
- CronJob (기본 매시간 실행, `concurrencyPolicy: Forbid`)

> **참고 - 인증 방식**
> 클러스터 안에서는 kubeconfig 파일이 없으므로 `--context`를 안 주면 자동으로 ServiceAccount 토큰(in-cluster config)을 씁니다.

> **참고 - 기본 동작은 보고 전용**
> 기본 args는 `--apply` 없이 **보고만** 합니다. 실제로 매시간 자동 패치까지 원하면 `k8s/cronjob.yaml`의 `args`에 `--apply`를 추가합니다. 사람 리뷰 없이 Deployment가 주기적으로 바뀐다는 뜻이니 신중히 적용하세요.

---

## 3. 검증

스케줄을 기다리지 않고 지금 바로 한 번 실행해서 확인합니다.

```bash
kubectl --context <EKS 컨텍스트> create job --from=cronjob/rightsizing-recommender manual-test
kubectl --context <EKS 컨텍스트> logs job/manual-test
```

---

## 4. GitOps로 쓰기 (PR 자동 생성)

VPA(Vertical Pod Autoscaler)는 살아있는 클러스터 상태만 바꿀 수 있고, git에 있는 Deployment YAML은 절대 못 건드립니다. 이 도구는 `--open-pr`을 켜면 라이브 patch 대신 **그 YAML을 고친 PR을 직접 엽니다** - GitOps(ArgoCD/Flux)로 배포하는 팀한테는 이쪽이 훨씬 안전하고 익숙한 흐름입니다.

전제 조건:

1. 대상 Deployment에 그 파일이 어느 git 경로에 있는지 알려주는 annotation 필요:
   ```yaml
   metadata:
     annotations:
       rightsizing-recommender/git-path: k8s/apps/api/deployment.yaml
   ```
2. 그 파일을 담고 있는 GitHub 저장소에 쓰기 권한이 있는 PAT

PAT을 Secret으로 만듭니다 (매니페스트 파일에 토큰을 평문으로 넣지 않기 위해):

```bash
kubectl -n default create secret generic rightsizing-recommender-github \
  --from-literal=token=<repo 쓰기 권한 있는 PAT>
```

매니페스트를 받아서 `args`/`env` 두 곳을 고칩니다.

```bash
curl -O https://raw.githubusercontent.com/wlstmd/k8s-rightsizing-recommender/main/k8s/cronjob.yaml
```

```yaml
args:
  - --namespace
  - default
  - --interval
  - 10s
  - --duration
  - 60s
  - --patch-out
  - /tmp/patched
  - --open-pr           # 추가
  - --git-repo          # 추가
  - owner/infra-repo    # 추가 - 실제 GitOps 저장소로 바꿀 것
env:
  - name: GITHUB_TOKEN
    valueFrom:
      secretKeyRef:
        name: rightsizing-recommender-github
        key: token
```

아래의 명령어로 적용합니다.

```bash
kubectl --context <EKS 컨텍스트> apply -f k8s/cronjob.yaml
```