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
// cfg.BaseBranch. Returns the PR's html_url.
func openPullRequest(cfg *gitPRConfig, r Recommendation) (string, error) {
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

	body := fmt.Sprintf("자동 생성된 rightsizing 추천입니다.\n\n```diff\n%s\n```\n", renderDiff(r))
	prURL, err := cfg.createPR(commitMsg, body, branch, cfg.BaseBranch)
	if err != nil {
		return "", fmt.Errorf("opening PR: %w", err)
	}
	return prURL, nil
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
