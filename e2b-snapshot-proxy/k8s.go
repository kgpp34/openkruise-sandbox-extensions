package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// K8sLiteClient queries in-cluster Kubernetes API using the Pod's ServiceAccount token
// without pulling in heavy client-go dependencies.
type K8sLiteClient struct {
	baseURL   string
	token     string
	namespace string
	httpCli   *http.Client
}

type TemplateInfo struct {
	TemplateID string   `json:"templateID"`
	Aliases    []string `json:"aliases,omitempty"`
	CPUCount   int      `json:"cpuCount"`
	MemoryMB   int      `json:"memoryMB"`
	DiskSizeMB int      `json:"diskSizeMB"`
}

func NewInClusterK8sClient(namespace string) *K8sLiteClient {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	tokenBytes, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/token")
	if host == "" || port == "" || err != nil {
		return nil
	}
	caBytes, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/ca.crt")
	tlsCfg := &tls.Config{InsecureSkipVerify: true}
	if err == nil {
		pool := x509.NewCertPool()
		if pool.AppendCertsFromPEM(caBytes) {
			tlsCfg = &tls.Config{RootCAs: pool}
		}
	}
	if namespace == "" {
		namespace = "sandbox-system"
	}
	return &K8sLiteClient{
		baseURL:   fmt.Sprintf("https://%s:%s", host, port),
		token:     strings.TrimSpace(string(tokenBytes)),
		namespace: namespace,
		httpCli: &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{TLSClientConfig: tlsCfg},
		},
	}
}

func (k *K8sLiteClient) get(ctx context.Context, path string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.baseURL+path, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+k.token)
	req.Header.Set("Accept", "application/json")
	resp, err := k.httpCli.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return body, resp.StatusCode, err
}

func (k *K8sLiteClient) ListTemplates(ctx context.Context) ([]TemplateInfo, error) {
	if k == nil {
		return nil, fmt.Errorf("in-cluster k8s client unavailable")
	}
	path := fmt.Sprintf("/apis/agents.kruise.io/v1alpha1/namespaces/%s/sandboxsets", url.PathEscape(k.namespace))
	body, code, err := k.get(ctx, path)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("k8s list sandboxsets http %d: %s", code, string(body))
	}
	var raw struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Resources struct {
								Limits   map[string]string `json:"limits"`
								Requests map[string]string `json:"requests"`
							} `json:"resources"`
						} `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	out := make([]TemplateInfo, 0, len(raw.Items))
	for _, it := range raw.Items {
		cpu, mem := 2, 2048
		if len(it.Spec.Template.Spec.Containers) > 0 {
			res := it.Spec.Template.Spec.Containers[0].Resources
			if v := firstNonEmpty(res.Limits["cpu"], res.Requests["cpu"]); v != "" {
				cpu = parseCPU(v, cpu)
			}
			if v := firstNonEmpty(res.Limits["memory"], res.Requests["memory"]); v != "" {
				mem = parseMemoryMB(v, mem)
			}
		}
		out = append(out, TemplateInfo{
			TemplateID: it.Metadata.Name,
			Aliases:    []string{it.Metadata.Name},
			CPUCount:   cpu,
			MemoryMB:   mem,
			DiskSizeMB: 8192,
		})
	}
	return out, nil
}

func (k *K8sLiteClient) resolvePodAndContainer(ctx context.Context, sandboxID string) (podName, containerName string) {
	// 1. Query Sandbox CRs to map short sandboxID (e.g. aoqmcqdfaaabe) -> real Sandbox/Pod name (e.g. dev-python-jfs-xxxxx)
	sbxPath := fmt.Sprintf("/apis/agents.kruise.io/v1alpha1/namespaces/%s/sandboxes", url.PathEscape(k.namespace))
	if body, code, err := k.get(ctx, sbxPath); err == nil && code == http.StatusOK {
		var list struct {
			Items []struct {
				Metadata struct {
					Name        string            `json:"name"`
					Labels      map[string]string `json:"labels"`
					Annotations map[string]string `json:"annotations"`
				} `json:"metadata"`
				Spec struct {
					Template struct {
						Spec struct {
							Containers []struct {
								Name string `json:"name"`
							} `json:"containers"`
						} `json:"spec"`
					} `json:"template"`
				} `json:"spec"`
			} `json:"items"`
		}
		if json.Unmarshal(body, &list) == nil {
			for _, it := range list.Items {
				matched := it.Metadata.Name == sandboxID
				if !matched {
					for _, v := range it.Metadata.Labels {
						if v == sandboxID || strings.Contains(v, sandboxID) {
							matched = true
							break
						}
					}
				}
				if !matched {
					for _, v := range it.Metadata.Annotations {
						if v == sandboxID || strings.Contains(v, sandboxID) {
							matched = true
							break
						}
					}
				}
				if matched {
					podName = it.Metadata.Name
					if len(it.Spec.Template.Spec.Containers) > 0 {
						containerName = it.Spec.Template.Spec.Containers[0].Name
					}
					return podName, containerName
				}
			}
		}
	}
	return sandboxID, ""
}

func (k *K8sLiteClient) GetSandboxLogs(ctx context.Context, sandboxID string, tailLines int) (string, error) {
	if k == nil {
		return "", fmt.Errorf("in-cluster k8s client unavailable")
	}
	if tailLines <= 0 {
		tailLines = 200
	}
	podName, containerName := k.resolvePodAndContainer(ctx, sandboxID)
	q := fmt.Sprintf("tailLines=%d", tailLines)
	if containerName != "" {
		q += "&container=" + url.QueryEscape(containerName)
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/log?%s",
		url.PathEscape(k.namespace), url.PathEscape(podName), q)
	body, code, err := k.get(ctx, path)
	if err != nil {
		return "", err
	}
	// If multi-container pod requires container name, fetch pod spec to pick first container
	if code == http.StatusBadRequest && containerName == "" && strings.Contains(string(body), "container name must be specified") {
		podPath := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", url.PathEscape(k.namespace), url.PathEscape(podName))
		if pBody, pCode, pErr := k.get(ctx, podPath); pErr == nil && pCode == http.StatusOK {
			var pod struct {
				Spec struct {
					Containers []struct {
						Name string `json:"name"`
					} `json:"containers"`
				} `json:"spec"`
			}
			if json.Unmarshal(pBody, &pod) == nil && len(pod.Spec.Containers) > 0 {
				path2 := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/log?tailLines=%d&container=%s",
					url.PathEscape(k.namespace), url.PathEscape(podName), tailLines, url.QueryEscape(pod.Spec.Containers[0].Name))
				body, code, err = k.get(ctx, path2)
				if err != nil {
					return "", err
				}
			}
		}
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("k8s pod log http %d (pod=%s): %s", code, podName, strings.TrimSpace(string(body)))
	}
	return string(body), nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func parseCPU(s string, fallback int) int {
	if strings.HasSuffix(s, "m") {
		if n, err := strconv.Atoi(strings.TrimSuffix(s, "m")); err == nil && n > 0 {
			c := (n + 999) / 1000
			if c < 1 {
				c = 1
			}
			return c
		}
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
		return int(f + 0.5)
	}
	return fallback
}

func parseMemoryMB(s string, fallback int) int {
	switch {
	case strings.HasSuffix(s, "Gi"):
		if n, err := strconv.Atoi(strings.TrimSuffix(s, "Gi")); err == nil {
			return n * 1024
		}
	case strings.HasSuffix(s, "Mi"):
		if n, err := strconv.Atoi(strings.TrimSuffix(s, "Mi")); err == nil {
			return n
		}
	case strings.HasSuffix(s, "G"):
		if n, err := strconv.Atoi(strings.TrimSuffix(s, "G")); err == nil {
			return n * 1000
		}
	case strings.HasSuffix(s, "M"):
		if n, err := strconv.Atoi(strings.TrimSuffix(s, "M")); err == nil {
			return n
		}
	}
	return fallback
}
