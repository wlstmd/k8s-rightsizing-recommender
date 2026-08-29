package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	metricsclientset "k8s.io/metrics/pkg/client/clientset/versioned"
)

func main() {
	flag.Usage = printUsage

	var (
		namespace    = flag.String("namespace", "default", "스캔할 네임스페이스")
		kubeconfig   = flag.String("kubeconfig", defaultKubeconfig(), "kubeconfig 파일 경로")
		context      = flag.String("context", "", "사용할 kubeconfig 컨텍스트 (비우면 현재 컨텍스트)")
		interval     = flag.Duration("interval", 5*time.Second, "메트릭 샘플링 간격 (예: 5s)")
		duration     = flag.Duration("duration", 60*time.Second, "전체 샘플링 시간 (예: 60s) — p50/p95 계산에 쓰일 샘플을 이 기간 동안 모음")
		applyPatch   = flag.Bool("apply", false, "추천만 출력하지 않고 실제로 클러스터의 Deployment에 패치를 적용")
		patchOutDir  = flag.String("patch-out", "demo/patched", "kubectl apply 가능한 패치 파일을 저장할 디렉터리")
		openPR       = flag.Bool("open-pr", false, "GitOps 저장소의 Deployment YAML을 고친 PR을 자동으로 엶 (대상 Deployment에 \""+GitPathAnnotation+"\" annotation 필요, GITHUB_TOKEN 환경변수 필요)")
		gitRepo      = flag.String("git-repo", "", "--open-pr 대상 GitHub 저장소, \"owner/repo\" 형식")
		gitBranch    = flag.String("git-base-branch", "main", "--open-pr가 PR을 겨냥할 베이스 브랜치")
		minChange    = flag.Float64("min-change-percent", 10, "CPU/메모리 요청값 변화가 이 비율(%) 미만이면 --apply/--open-pr을 건너뜀 (소음 방지)")
		maxReduction = flag.Float64("max-reduction-percent", 50, "한 번에 이 비율(%) 넘게 줄이는 추천은 --open-pr PR에 검토 요청 표시를 붙임 (막지는 않음)")
	)
	flag.Parse()

	policy := SafetyPolicy{MinChangePercent: *minChange, MaxReductionPercent: *maxReduction}

	var gitCfg *gitPRConfig
	if *openPR {
		var err error
		gitCfg, err = newGitPRConfig(*gitRepo, *gitBranch, os.Getenv("GITHUB_TOKEN"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "--open-pr config error:", err)
			os.Exit(1)
		}
	}

	cfg, err := buildConfig(*kubeconfig, *context)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kubeconfig error:", err)
		os.Exit(1)
	}

	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "clientset error:", err)
		os.Exit(1)
	}

	metricsClient, err := metricsclientset.NewForConfig(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "metrics clientset error:", err)
		os.Exit(1)
	}

	targets, err := discoverTargets(clientset, *namespace)
	if err != nil {
		fmt.Fprintln(os.Stderr, "discovery error:", err)
		os.Exit(1)
	}
	if len(targets) == 0 {
		fmt.Println("no deployments found in namespace", *namespace)
		return
	}

	fmt.Printf("수집 대상: %d개 컨테이너, %s 간격으로 %s 동안 샘플링\n\n", len(targets), interval.String(), duration.String())

	if err := collect(metricsClient, *namespace, targets, *interval, *duration); err != nil {
		fmt.Fprintln(os.Stderr, "collection error:", err)
		os.Exit(1)
	}

	if err := annotateRestarts(clientset, *namespace, targets); err != nil {
		fmt.Fprintln(os.Stderr, "restart-status warning:", err)
	}

	recs := buildRecommendations(targets, *namespace, *duration)
	printReport(recs)

	if len(recs) == 0 {
		return
	}

	if err := os.MkdirAll(*patchOutDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "patch-out mkdir error:", err)
		os.Exit(1)
	}

	for _, r := range recs {
		if r.Verdict == VerdictWellSized {
			continue
		}
		diffText := renderDiff(r)
		fmt.Println(diffText)

		patchPath := filepath.Join(*patchOutDir, fmt.Sprintf("%s.json", r.Deployment))
		if err := writeJSONPatch(patchPath, r); err != nil {
			fmt.Fprintln(os.Stderr, "patch write error:", err)
			continue
		}
		fmt.Printf("  → 패치 파일: %s\n", patchPath)
		fmt.Printf("  → 적용 명령: kubectl patch deployment %s -n %s --type=json --patch-file=%s\n\n", r.Deployment, *namespace, patchPath)

		verdict := policy.evaluate(r)
		if verdict == policySkipTooSmall {
			fmt.Printf("  ⏭ CPU/메모리 변화가 %.0f%% 미만이라 --apply/--open-pr을 건너뜀 (--min-change-percent)\n\n", *minChange)
			continue
		}

		if *applyPatch {
			if verdict == policyWarnLargeReduction {
				fmt.Printf("  ⚠ %.0f%% 넘는 감소라 라이브 --apply는 건너뜀 — --open-pr로 사람 리뷰를 거치는 걸 권장\n\n", *maxReduction)
			} else if err := applyJSONPatch(clientset, *namespace, r); err != nil {
				fmt.Fprintln(os.Stderr, "apply error:", err)
			} else {
				fmt.Printf("  ✓ 클러스터에 실제로 적용됨: deployment/%s\n\n", r.Deployment)
			}
		}

		if gitCfg != nil {
			prURL, err := openPullRequest(gitCfg, r, policy)
			if err != nil {
				fmt.Fprintf(os.Stderr, "  PR 생성 실패 (deployment/%s): %v\n\n", r.Deployment, err)
			} else {
				fmt.Printf("  ✓ PR 생성됨: %s\n\n", prURL)
			}
		}
	}
}

func printUsage() {
	fmt.Fprint(os.Stderr, `rightsizing-recommender — Kubernetes 워크로드의 CPU/메모리 requests/limits가
실제 사용 패턴과 맞는지 검사하고, 바로 적용 가능한 패치까지 생성합니다.

사용법:
  rightsizing-recommender [옵션]

예시:
  # 현재 kubeconfig 컨텍스트, default 네임스페이스에서 60초 샘플링 후 추천만 출력
  rightsizing-recommender

  # kind 데모 클러스터, 40초 샘플링, 실제로 클러스터에 패치까지 적용
  rightsizing-recommender --context kind-rightsizing-demo --duration 40s --apply

  # 라이브 patch 대신 GitOps 저장소에 PR을 여는 방식 (GITHUB_TOKEN 필요)
  rightsizing-recommender --open-pr --git-repo owner/infra-repo

  # 변화가 5% 미만이면 건너뛰고, 40% 넘게 줄이는 건 PR에 검토 표시
  rightsizing-recommender --open-pr --git-repo owner/infra-repo \
      --min-change-percent 5 --max-reduction-percent 40

옵션:
`)
	flag.PrintDefaults()
}

func defaultKubeconfig() string {
	if kc := os.Getenv("KUBECONFIG"); kc != "" {
		return kc
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".kube", "config")
}

func buildConfig(kubeconfigPath, contextName string) (*rest.Config, error) {
	// Inside a pod (e.g. the CronJob deployment) there's no kubeconfig file —
	// use the ServiceAccount token client-go mounts automatically instead.
	// Skipped when --context is explicit: that always means "use my
	// kubeconfig", even when run from inside a cluster (e.g. debugging).
	if contextName == "" {
		if cfg, err := rest.InClusterConfig(); err == nil {
			return cfg, nil
		}
	}

	overrides := &clientcmd.ConfigOverrides{}
	if contextName != "" {
		overrides.CurrentContext = contextName
	}
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfigPath},
		overrides,
	)
	return loader.ClientConfig()
}
