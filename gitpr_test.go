package main

import (
	"strings"
	"testing"
	"time"
)

func TestPatchResourcesYAML(t *testing.T) {
	input := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: over-provisioned-app
  namespace: default
spec:
  replicas: 1
  selector:
    matchLabels:
      app: over-provisioned-app
  template:
    metadata:
      labels:
        app: over-provisioned-app
    spec:
      containers:
        - name: app
          image: alexeiled/stress-ng:latest-ubuntu
          command: ["stress-ng"]
          resources:
            requests:
              cpu: "500m"
              memory: "512Mi"
            limits:
              cpu: "1000m"
              memory: "1Gi"
`

	r := Recommendation{
		Container: "app",
		NewReqCPU: 127, NewReqMem: 25 * 1024 * 1024,
		NewLimCPU: 254, NewLimMem: 51 * 1024 * 1024,
	}

	out, err := patchResourcesYAML(input, "app", r)
	if err != nil {
		t.Fatalf("patchResourcesYAML: %v", err)
	}

	if out == input {
		t.Fatal("expected output to differ from input, got no changes")
	}

	want := []string{"cpu: 127m", "memory: 25Mi", "cpu: 254m", "memory: 51Mi"}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("expected output to contain %q, got:\n%s", w, out)
		}
	}

	// everything else about the file must be untouched
	unrelated := []string{"name: over-provisioned-app", "image: alexeiled/stress-ng:latest-ubuntu", "app: over-provisioned-app"}
	for _, u := range unrelated {
		if !strings.Contains(out, u) {
			t.Errorf("expected unrelated line %q to survive unchanged, got:\n%s", u, out)
		}
	}

	// old values must be gone
	stale := []string{"500m", "512Mi", "1000m", `"1Gi"`}
	for _, s := range stale {
		if strings.Contains(out, s) {
			t.Errorf("expected stale value %q to be replaced, got:\n%s", s, out)
		}
	}
}

func TestPatchResourcesYAML_MultiContainer(t *testing.T) {
	input := `spec:
  template:
    spec:
      containers:
        - name: sidecar
          resources:
            requests:
              cpu: "10m"
              memory: "16Mi"
        - name: app
          resources:
            requests:
              cpu: "500m"
              memory: "512Mi"
            limits:
              cpu: "1000m"
              memory: "1Gi"
`
	r := Recommendation{
		Container: "app",
		NewReqCPU: 100, NewReqMem: 100 * 1024 * 1024,
		NewLimCPU: 200, NewLimMem: 200 * 1024 * 1024,
	}

	out, err := patchResourcesYAML(input, "app", r)
	if err != nil {
		t.Fatalf("patchResourcesYAML: %v", err)
	}

	// sidecar's resources must be untouched
	if !strings.Contains(out, `cpu: "10m"`) || !strings.Contains(out, `memory: "16Mi"`) {
		t.Errorf("sidecar resources should be untouched, got:\n%s", out)
	}
	if !strings.Contains(out, "cpu: 100m") || !strings.Contains(out, "memory: 100Mi") {
		t.Errorf("expected app requests to be patched, got:\n%s", out)
	}
}

// Regression test: a single file with multiple "---"-separated Deployments
// that all name their container "app" (a very common convention) must only
// patch the document whose metadata.name matches r.Deployment.
func TestPatchResourcesYAML_MultiDocumentSameContainerName(t *testing.T) {
	input := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: over-provisioned-app
spec:
  template:
    spec:
      containers:
        - name: app
          resources:
            requests:
              cpu: "500m"
              memory: "512Mi"
            limits:
              cpu: "1000m"
              memory: "1Gi"
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: under-provisioned-app
spec:
  template:
    spec:
      containers:
        - name: app
          resources:
            requests:
              cpu: "50m"
              memory: "64Mi"
            limits:
              cpu: "200m"
              memory: "150Mi"
`
	r := Recommendation{
		Deployment: "under-provisioned-app",
		Container:  "app",
		NewReqCPU:  260, NewReqMem: 143 * 1024 * 1024,
		NewLimCPU: 418, NewLimMem: 228 * 1024 * 1024,
	}

	out, err := patchResourcesYAML(input, "app", r)
	if err != nil {
		t.Fatalf("patchResourcesYAML: %v", err)
	}

	// the FIRST deployment (over-provisioned-app) must be untouched
	if !strings.Contains(out, `cpu: "500m"`) || !strings.Contains(out, `memory: "512Mi"`) {
		t.Errorf("over-provisioned-app's resources should be untouched, got:\n%s", out)
	}
	// only under-provisioned-app must be patched
	if !strings.Contains(out, "cpu: 260m") || !strings.Contains(out, "memory: 143Mi") {
		t.Errorf("expected under-provisioned-app requests to be patched, got:\n%s", out)
	}
	if !strings.Contains(out, "cpu: 418m") || !strings.Contains(out, "memory: 228Mi") {
		t.Errorf("expected under-provisioned-app limits to be patched, got:\n%s", out)
	}
}

func TestRenderPRBody(t *testing.T) {
	r := Recommendation{
		Deployment: "api", Namespace: "production", Container: "app",
		ObservationWindow: 60 * time.Second,
		Reason:            "p95 사용량이 request 대비 CPU 20% 수준",
		CurReqCPU:         500, NewReqCPU: 300,
		CurReqMem: 512 * 1024 * 1024, NewReqMem: 350 * 1024 * 1024,
		P50CPU: 90, P95CPU: 98, P99CPU: 110,
	}

	body := renderPRBody(r, false, 50)

	for _, want := range []string{
		"production",      // namespace shows up
		"app",             // container shows up
		"Confidence",      // explainability fields present
		"Low (관찰 시간이 짧음)", // 60s window -> Low confidence
		"110m",            // p99 value rendered
		"-40%",            // CPU change percent (300 vs 500 = -40%)
		"30%",             // safety margin derived from cpuBuffer
	} {
		if !strings.Contains(body, want) {
			t.Errorf("renderPRBody() missing %q, got:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Safety policy") {
		t.Error("non-warn body should not include the safety policy banner")
	}

	warnBody := renderPRBody(r, true, 50)
	if !strings.Contains(warnBody, "Safety policy") {
		t.Error("warn=true body should include the safety policy banner")
	}
}

func TestPatchResourcesYAML_NoMatch(t *testing.T) {
	input := `spec:
  template:
    spec:
      containers:
        - name: other
          resources:
            requests:
              cpu: "10m"
`
	r := Recommendation{Container: "app", NewReqCPU: 100}
	out, err := patchResourcesYAML(input, "app", r)
	if err != nil {
		t.Fatalf("patchResourcesYAML: %v", err)
	}
	if out != input {
		t.Errorf("expected no changes when container name doesn't match, got:\n%s", out)
	}
}
