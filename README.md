# k8s-rightsizing-recommender

**GitOps-native Kubernetes Resource Rightsizing.** Kubernetes 워크로드의 CPU/메모리 사용량을 분석해서, 변경 이유와 근거(p50/p95/p99, 관찰 기간, 안전 마진)가 담긴 GitHub PR을 자동으로 엽니다. 라이브 클러스터를 직접 고치는 것도 지원하지만, 기본 지향점은 **git을 계속 source of truth로 유지하면서** 리소스를 최적화하는 것입니다.

클러스터에 **CronJob**으로 배포해서 씁니다.

## 특징

- CloudWatch 대신 클러스터 안의 **metrics-server**를 직접 붙잡고 실사용량 샘플링 (p50/p95/p99)
- **Explainable PR**: 단순 diff가 아니라 관찰 기간·신뢰도·안전 마진까지 담은 운영 문서 형태로 PR 생성
- **Safety Policy**: 변화가 너무 작으면 건너뛰고, 너무 크게 줄이는 추천은 자동으로 검토 요청 표시
- 라이브 patch(`--apply`)도 지원하지만 기본값이 아님 - 기본은 보고만 하거나 PR만 엶
- 이미지: `ghcr.io/wlstmd/k8s-rightsizing-recommender:latest` (공개)

## VPA와 뭐가 다른가

VPA(Vertical Pod Autoscaler)가 실행 중인 클러스터의 리소스를 최적화한다면, 이 도구는 **GitOps 환경의 선언적 리소스 설정을 최적화**합니다.

| | VPA | k8s-rightsizing-recommender |
|---|---|---|
| 최적화 대상 | 실행 중인 클러스터 상태 | git의 선언적 YAML |
| 적용 방식 | Pod 재시작으로 즉시 반영 | PR → 리뷰 → merge → GitOps 동기화 |
| Git과의 관계 | 무관 (git이 실제 값을 모르게 됨) | git이 계속 source of truth |
| 추천 근거 | 내부 알고리즘 | PR 본문에 p50/p95/p99·관찰 기간·안전 마진 명시 |

VPA가 클러스터 상태와 git을 갈라놓는 동안(Pod의 실제 CPU가 800m인데 git은 여전히 500m라고 말하는 상황), 이 도구는 그 변경 자체를 git 커밋으로 만들어서 git과 클러스터가 계속 같은 값을 말하게 합니다.

## 문제의식

대부분의 팀이 requests/limits를 감으로 설정하고 그 뒤로 다시 안 봅니다.

- **과할당**: request는 큰데 실사용은 작음 → 노드는 여유가 있는데도 스케줄러는 "꽉 찼다"고 판단해 새 파드를 못 올림
- **부족**: limit에 실사용이 계속 붙어있음 → CPU 쓰로틀링으로 레이턴시가 튀거나, 메모리는 OOMKilled로 이어짐

## 아키텍처

![프로젝트 아키텍처](assets/architecture-1.svg)

---

## 사전 준비

- 이미 떠 있는 EKS 클러스터
- 로컬(또는 CI)에 `aws` CLI, `kubectl` 설치
- `aws eks update-kubeconfig --region <리전> --name <클러스터 이름>`으로 kubeconfig에 컨텍스트 추가 (IAM에 `eks:DescribeCluster` 권한 필요)
- 그 IAM 주체가 K8s RBAC에서 아래 리소스를 쓸 수 있어야 함 (EKS는 [access entry](https://docs.aws.amazon.com/eks/latest/userguide/access-entries.html) 또는 `aws-auth` ConfigMap으로 IAM을 RBAC에 매핑)
  - `deployments` - get / list / patch
  - `pods` - get / list
  - `metrics.k8s.io` - get

## 1. metrics-server 확인

```bash
kubectl -n kube-system get deployment metrics-server
```

없다면 직접 설치:

```bash
kubectl apply -f https://github.com/kubernetes-sigs/metrics-server/releases/latest/download/components.yaml
kubectl -n kube-system rollout status deployment/metrics-server
```

## 2. CronJob 배포

`k8s/cronjob.yaml`은 이미 `ghcr.io/wlstmd/k8s-rightsizing-recommender:latest`를 가리키고 있으므로 바로 적용하면 됩니다.

```bash
kubectl --context <EKS 컨텍스트> apply -f https://raw.githubusercontent.com/wlstmd/k8s-rightsizing-recommender/main/k8s/cronjob.yaml
```

이 매니페스트 하나에 다음이 모두 포함되어 있습니다: ServiceAccount / ClusterRole / ClusterRoleBinding (Deployment get/list/patch, Pod get/list, metrics.k8s.io get) + CronJob (기본 매시간 실행, `concurrencyPolicy: Forbid`).

> **인증**: 클러스터 안에서는 kubeconfig 파일이 없으므로 `--context`를 안 주면 자동으로 ServiceAccount 토큰(in-cluster config)을 씁니다.
>
> **기본은 보고 전용**: 기본 args는 `--apply` 없이 보고만 합니다. 실제로 매시간 자동 패치까지 원하면 `args`에 `--apply`를 추가하세요 - 사람 리뷰 없이 Deployment가 주기적으로 바뀐다는 뜻이니 신중히.

## 3. 검증

스케줄을 기다리지 않고 지금 바로 한 번 실행해서 확인합니다.

```bash
kubectl --context <EKS 컨텍스트> create job --from=cronjob/rightsizing-recommender manual-test
kubectl --context <EKS 컨텍스트> logs job/manual-test
```

## 4. GitOps로 쓰기 (PR 자동 생성)

`--open-pr`을 켜면 라이브 patch 대신 git의 Deployment YAML을 고친 PR을 직접 엽니다.

**전제 조건**

1. 대상 Deployment에 그 파일의 git 경로를 알려주는 annotation:
   ```yaml
   metadata:
     annotations:
       rightsizing-recommender/git-path: k8s/apps/api/deployment.yaml
   ```
2. 그 파일을 담고 있는 GitHub 저장소에 쓰기 권한이 있는 PAT

**PR 본문 예시** (단순 diff가 아니라 운영 문서 형태로 생성됩니다):

```markdown
## Rightsizing Recommendation

| | |
|---|---|
| Workload | `over-provisioned-app` |
| Namespace | `default` |
| Container | `app` |
| Observation window | 1m0s |
| Confidence | Low (관찰 시간이 짧음) |

### CPU
| | Current | Recommended | Change |
|---|---|---|---|
| Request | 500m | 127m | -75% |
| p50 / p95 / p99 usage | 98m / 98m / 98m | | |

**Safety margin:** recommended values include a 30% buffer on top of observed p95...
```

- **Confidence**는 `--duration`(관찰 시간)이 짧을수록 Low로 표시됩니다 - 기본값 60초는 정직하게 Low입니다. 매 실행마다 새로 샘플링하고 과거 이력을 누적하지 않는다는 한계 때문입니다 (아래 "한계" 참고). 신뢰도를 올리려면 `--duration`을 늘리세요.
- **Safety Policy**: `--min-change-percent`(기본 10%)보다 변화가 작으면 PR을 만들지 않고, `--max-reduction-percent`(기본 50%)보다 크게 줄이는 추천은 PR 제목에 `⚠️`를 붙이고 본문에 검토 요청 배너를 넣습니다. PR 자체는 항상 열립니다 - 막는 게 아니라 표시만 합니다.

**설정하기**

PAT을 Secret으로 만듭니다 (매니페스트에 토큰을 평문으로 넣지 않기 위해):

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
  - --open-pr                 # 추가
  - --git-repo                # 추가
  - owner/infra-repo          # 추가 - 실제 GitOps 저장소로 바꿀 것
  - --min-change-percent      # 선택 - 기본 10
  - "10"
  - --max-reduction-percent   # 선택 - 기본 50
  - "50"
env:
  - name: GITHUB_TOKEN
    valueFrom:
      secretKeyRef:
        name: rightsizing-recommender-github
        key: token
```

```bash
kubectl --context <EKS 컨텍스트> apply -f k8s/cronjob.yaml
```