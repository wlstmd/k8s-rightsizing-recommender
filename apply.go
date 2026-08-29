package main

import (
	"context"
	"encoding/json"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

func applyJSONPatch(clientset kubernetes.Interface, namespace string, r Recommendation) error {
	ops := []jsonPatchOp{
		{Op: "replace", Path: "/spec/template/spec/containers/0/resources/requests/cpu", Value: fmtCPU(r.NewReqCPU)},
		{Op: "replace", Path: "/spec/template/spec/containers/0/resources/requests/memory", Value: fmtMem(r.NewReqMem)},
		{Op: "replace", Path: "/spec/template/spec/containers/0/resources/limits/cpu", Value: fmtCPU(r.NewLimCPU)},
		{Op: "replace", Path: "/spec/template/spec/containers/0/resources/limits/memory", Value: fmtMem(r.NewLimMem)},
	}
	patchBytes, err := json.Marshal(ops)
	if err != nil {
		return err
	}
	_, err = clientset.AppsV1().Deployments(namespace).Patch(
		context.Background(), r.Deployment, types.JSONPatchType, patchBytes, metav1.PatchOptions{},
	)
	return err
}
