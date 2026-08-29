package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// gitPRConfig holds what's needed to turn a Recommendation into a PR against
// the GitOps repo that owns the Deployment's manifest, instead of (or
// alongside) patching the live object directly. This is the tool's actual
// differentiator over VPA: VPA can only ever change live cluster state, it
// has no concept of the YAML source of truth in git.
type gitPRConfig struct {
	Owner      string
	Repo       string
	BaseBranch string
	Token      string
	httpClient *http.Client
}

func newGitPRConfig(repoFlag, baseBranch, token string) (*gitPRConfig, error) {
	parts := strings.SplitN(repoFlag, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, fmt.Errorf("--git-repo must be \"owner/repo\", got %q", repoFlag)
	}
	if token == "" {
		return nil, fmt.Errorf("GITHUB_TOKEN env var not set (needed for --open-pr)")
	}
	return &gitPRConfig{
		Owner:      parts[0],
		Repo:       parts[1],
		BaseBranch: baseBranch,
		Token:      token,
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}, nil
}

// openPullRequest patches r's container resources into the YAML file at
// r.GitPath (on a new branch off cfg.BaseBranch) and opens a PR back into
// cfg.BaseBranch. If policy flags r as a large reduction, the PR (title +
// body banner) is marked for closer review — it's still opened, never
// blocked; SafetyPolicy only decides what to highlight, not what to
// suppress. Returns the PR's html_url.
func openPullRequest(cfg *gitPRConfig, r Recommendation, policy SafetyPolicy) (string, error) {
	if r.GitPath == "" {
		return "", fmt.Errorf("no %s annotation on deployment/%s — nothing to PR", GitPathAnnotation, r.Deployment)
	}

	content, sha, err := cfg.getFile(r.GitPath, cfg.BaseBranch)
	if err != nil {
		return "", fmt.Errorf("fetching %s: %w", r.GitPath, err)
	}

	patched, err := patchResourcesYAML(content, r.Container, r)
	if err != nil {
		return "", fmt.Errorf("patching %s: %w", r.GitPath, err)
	}
	if patched == content {
		return "", fmt.Errorf("no matching \"- name: %s\" resources block found in %s (only simple, kubectl-style YAML is supported)", r.Container, r.GitPath)
	}

	branch := fmt.Sprintf("rightsizing/%s-%d", r.Deployment, time.Now().Unix())
	if err := cfg.createBranch(branch, cfg.BaseBranch); err != nil {
		return "", fmt.Errorf("creating branch: %w", err)
	}

	commitMsg := fmt.Sprintf("rightsizing: adjust %s/%s resources", r.Deployment, r.Container)
	if err := cfg.updateFile(r.GitPath, patched, sha, branch, commitMsg); err != nil {
		return "", fmt.Errorf("committing patch: %w", err)
	}

	warn := policy.evaluate(r) == policyWarnLargeReduction
	title := commitMsg
	if warn {
		title = "⚠️ " + title
	}
	prURL, err := cfg.createPR(title, renderPRBody(r, warn, policy.MaxReductionPercent), branch, cfg.BaseBranch)
	if err != nil {
		return "", fmt.Errorf("opening PR: %w", err)
	}
	return prURL, nil
}

// renderPRBody turns a Recommendation into a self-contained operational
// doc, not just a diff — the goal is that a reviewer can decide whether to
// merge from the PR description alone, without cross-referencing metrics
// dashboards. This is what separates "a bot that copies VPA's number into a
// diff" from an actual explainable recommendation.
func renderPRBody(r Recommendation, warn bool, maxReductionPercent float64) string {
	var b strings.Builder

	if warn {
		fmt.Fprintf(&b, "> ⚠️ **Safety policy: large reduction.** 이 추천은 최소 하나의 리소스를 %.0f%% 넘게 줄입니다. 짧은 관찰 창에서 나온 추천이 지나치게 공격적일 수 있으니 병합 전에 직접 확인해 주세요.\n\n",
			maxReductionPercent)
	}

	fmt.Fprintf(&b, "## Rightsizing Recommendation\n\n")
	fmt.Fprintf(&b, "| | |\n|---|---|\n")
	fmt.Fprintf(&b, "| Workload | `%s` |\n", r.Deployment)
	fmt.Fprintf(&b, "| Namespace | `%s` |\n", r.Namespace)
	fmt.Fprintf(&b, "| Container | `%s` |\n", r.Container)
	fmt.Fprintf(&b, "| Observation window | %s |\n", r.ObservationWindow)
	fmt.Fprintf(&b, "| Confidence | %s |\n", r.Confidence())

	fmt.Fprintf(&b, "\n### CPU\n\n")
	fmt.Fprintf(&b, "| | Current | Recommended | Change |\n|---|---|---|---|\n")
	fmt.Fprintf(&b, "| Request | %s | %s | %+.0f%% |\n", fmtCPU(r.CurReqCPU), fmtCPU(r.NewReqCPU), r.CPUChangePercent())
	fmt.Fprintf(&b, "| Limit | %s | %s | |\n", fmtCPU(r.CurLimCPU), fmtCPU(r.NewLimCPU))
	fmt.Fprintf(&b, "| p50 / p95 / p99 usage | %s / %s / %s | | |\n", fmtCPU(r.P50CPU), fmtCPU(r.P95CPU), fmtCPU(r.P99CPU))

	fmt.Fprintf(&b, "\n### Memory\n\n")
	fmt.Fprintf(&b, "| | Current | Recommended | Change |\n|---|---|---|---|\n")
	fmt.Fprintf(&b, "| Request | %s | %s | %+.0f%% |\n", fmtMem(r.CurReqMem), fmtMem(r.NewReqMem), r.MemChangePercent())
	fmt.Fprintf(&b, "| Limit | %s | %s | |\n", fmtMem(r.CurLimMem), fmtMem(r.NewLimMem))
	fmt.Fprintf(&b, "| p50 / p95 / p99 usage | %s / %s / %s | | |\n", fmtMem(r.P50Mem), fmtMem(r.P95Mem), fmtMem(r.P99Mem))

	fmt.Fprintf(&b, "\n**Reason:** %s\n\n", r.Reason)
	fmt.Fprintf(&b, "**Safety margin:** recommended values include a %.0f%% buffer on top of observed p95 (see `cpuBuffer`/`memBuffer` in recommend.go) — they're not a bare-minimum fit.\n\n", (cpuBuffer-1)*100)

	fmt.Fprintf(&b, "<details><summary>Raw diff</summary>\n\n```diff\n%s\n```\n\n</details>\n", renderDiff(r))
	fmt.Fprintf(&b, "\n---\n[k8s-rightsizing-recommender](https://github.com/wlstmd/k8s-rightsizing-recommender)가 자동 생성했습니다.\n")

	return b.String()
}

// patchResourcesYAML finds the "- name: <container>" block in a Deployment
// manifest and rewrites the cpu/memory values under its resources.requests
// and resources.limits. It's a targeted line scanner, not a full YAML
// parser — it only understands the common kubectl-style layout (2-space
// indent, container name on the same line as "- name:"), matching how this
// project's own demo/workloads.yaml and most real manifests are formatted.
// Anything more exotic (Kustomize patches, Helm templates) isn't handled;
// see DETAILS.md limitations.
//
// A file can hold multiple "---"-separated Deployments that reuse the same
// container name (e.g. every Deployment's single container called "app" —
// a very common convention), so this only patches within the document whose
// metadata.name matches r.Deployment, not just the first container name
// match in the whole file.
func patchResourcesYAML(content, container string, r Recommendation) (string, error) {
	docSep := regexp.MustCompile(`(?m)^---[ \t]*$`)
	bounds := docSep.FindAllStringIndex(content, -1)
	if len(bounds) == 0 {
		return patchResourcesYAMLDoc(content, container, r), nil
	}

	start := 0
	var out strings.Builder
	patched := false
	for _, b := range bounds {
		doc := content[start:b[0]]
		out.WriteString(patchDocIfMatches(doc, r.Deployment, container, r, &patched))
		out.WriteString(content[b[0]:b[1]])
		start = b[1]
	}
	out.WriteString(patchDocIfMatches(content[start:], r.Deployment, container, r, &patched))

	return out.String(), nil
}

// deploymentNameRe matches a Deployment's own metadata.name — a bare
// (non-list-item) "name:" at shallow indent, distinct from a container's
// "- name:" list entry which is always indented under containers:.
var deploymentNameRe = regexp.MustCompile(`(?m)^\s{0,4}name:\s*"?([^"\s]+)"?\s*$`)

func patchDocIfMatches(doc, deployment, container string, r Recommendation, patched *bool) string {
	if *patched {
		return doc
	}
	m := deploymentNameRe.FindStringSubmatch(doc)
	if m == nil || m[1] != deployment {
		return doc
	}
	result := patchResourcesYAMLDoc(doc, container, r)
	if result != doc {
		*patched = true
	}
	return result
}

func patchResourcesYAMLDoc(content, container string, r Recommendation) string {
	lines := strings.Split(content, "\n")

	nameRe := regexp.MustCompile(`^-\s*name:\s*"?` + regexp.QuoteMeta(container) + `"?\s*$`)

	inContainer := false
	containerIndent := -1
	inResources := false
	resourcesIndent := -1
	section := "" // "requests" or "limits"
	sectionIndent := -1

	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmed)

		if !inContainer {
			if nameRe.MatchString(trimmed) {
				inContainer = true
				containerIndent = indent
			}
			continue
		}

		// left the container block (next list item at the same or shallower level)
		if trimmed != "" && indent <= containerIndent && strings.HasPrefix(trimmed, "-") {
			break
		}

		if !inResources {
			if trimmed == "resources:" {
				inResources = true
				resourcesIndent = indent
			}
			continue
		}

		// left the resources block
		if trimmed != "" && indent <= resourcesIndent {
			break
		}

		switch trimmed {
		case "requests:":
			section = "requests"
			sectionIndent = indent
			continue
		case "limits:":
			section = "limits"
			sectionIndent = indent
			continue
		}

		if section == "" {
			continue
		}
		if trimmed != "" && indent <= sectionIndent {
			section = ""
			continue
		}

		pad := strings.Repeat(" ", indent)
		switch {
		case strings.HasPrefix(trimmed, "cpu:"):
			val := fmtCPU(map[string]int64{"requests": r.NewReqCPU, "limits": r.NewLimCPU}[section])
			lines[i] = pad + "cpu: " + val
		case strings.HasPrefix(trimmed, "memory:"):
			val := fmtMem(map[string]int64{"requests": r.NewReqMem, "limits": r.NewLimMem}[section])
			lines[i] = pad + "memory: " + val
		}
	}

	return strings.Join(lines, "\n")
}

func (cfg *gitPRConfig) do(method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}

	req, err := http.NewRequest(method, "https://api.github.com"+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")

	resp, err := cfg.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, string(respBody))
	}
	if out != nil {
		return json.Unmarshal(respBody, out)
	}
	return nil
}

func (cfg *gitPRConfig) getFile(path, ref string) (content, sha string, err error) {
	var out struct {
		Content string `json:"content"`
		SHA     string `json:"sha"`
	}
	url := fmt.Sprintf("/repos/%s/%s/contents/%s?ref=%s", cfg.Owner, cfg.Repo, path, ref)
	if err := cfg.do(http.MethodGet, url, nil, &out); err != nil {
		return "", "", err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	if err != nil {
		return "", "", fmt.Errorf("decoding file content: %w", err)
	}
	return string(raw), out.SHA, nil
}

func (cfg *gitPRConfig) createBranch(newBranch, fromBranch string) error {
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	getURL := fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", cfg.Owner, cfg.Repo, fromBranch)
	if err := cfg.do(http.MethodGet, getURL, nil, &ref); err != nil {
		return err
	}

	createURL := fmt.Sprintf("/repos/%s/%s/git/refs", cfg.Owner, cfg.Repo)
	body := map[string]string{"ref": "refs/heads/" + newBranch, "sha": ref.Object.SHA}
	return cfg.do(http.MethodPost, createURL, body, nil)
}

func (cfg *gitPRConfig) updateFile(path, newContent, sha, branch, message string) error {
	url := fmt.Sprintf("/repos/%s/%s/contents/%s", cfg.Owner, cfg.Repo, path)
	body := map[string]string{
		"message": message,
		"content": base64.StdEncoding.EncodeToString([]byte(newContent)),
		"sha":     sha,
		"branch":  branch,
	}
	return cfg.do(http.MethodPut, url, body, nil)
}

func (cfg *gitPRConfig) createPR(title, body, head, base string) (string, error) {
	var out struct {
		HTMLURL string `json:"html_url"`
	}
	url := fmt.Sprintf("/repos/%s/%s/pulls", cfg.Owner, cfg.Repo)
	reqBody := map[string]string{"title": title, "body": body, "head": head, "base": base}
	if err := cfg.do(http.MethodPost, url, reqBody, &out); err != nil {
		return "", err
	}
	return out.HTMLURL, nil
}
