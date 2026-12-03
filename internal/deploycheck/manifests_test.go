package deploycheck

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func repoFile(t *testing.T, rel string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("caller")
	}
	path := filepath.Join(filepath.Dir(file), "..", "..", rel)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestStandaloneNetworkPolicyAllowsMariaDBOnlyNarrowly(t *testing.T) {
	body := repoFile(t, "deploy/manifests/networkpolicy.yaml")
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "0.0.0.0/0") {
			t.Fatal("egress must not allow every destination")
		}
	}
	if !strings.Contains(body, "app.kubernetes.io/component: mariadb") {
		t.Fatal("in-cluster MariaDB selector missing")
	}
	if !strings.Contains(body, "port: 3306") {
		t.Fatal("MariaDB port missing")
	}
	if !strings.Contains(body, "port: 4443") {
		t.Fatal("ECS management port missing")
	}
	if !strings.Contains(body, "203.0.113.10/32") || !strings.Contains(body, "port: 3307") {
		t.Fatal("external database / nondefault port example missing")
	}
}

func TestStandaloneNetworkPolicyRestrictsDNSPeers(t *testing.T) {
	body := repoFile(t, "deploy/manifests/networkpolicy.yaml")
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "to: []") {
			t.Fatal("DNS egress must not use an empty destination list")
		}
	}

	const dnsRule = `    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: kube-system
          podSelector:
            matchLabels:
              k8s-app: kube-dns
      ports:
        - protocol: UDP
          port: 53
        - protocol: TCP
          port: 53`
	if !strings.Contains(body, dnsRule) {
		t.Fatal("DNS egress must allow TCP and UDP port 53 only to kube-dns pods")
	}
	if strings.Count(body, "port: 53") != 2 {
		t.Fatal("DNS ports must appear only in the restricted kube-dns rule")
	}
}

func TestReadinessProbeIsServingNotDependencyHealth(t *testing.T) {
	body := repoFile(t, "deploy/manifests/deployment.yaml")
	if !strings.Contains(body, "path: /storage/health/live") {
		t.Fatal("readiness probe must use the serving live endpoint")
	}
	if strings.Contains(body, "path: /storage/health/ready") {
		t.Fatal("readiness probe still uses ECS dependency health")
	}
	readme := repoFile(t, "README.md")
	if !strings.Contains(readme, "readinessPath: /health/live") {
		t.Fatal("Phoenix readinessPath override not documented")
	}
}

func TestReferenceDeploymentRequiresUIToken(t *testing.T) {
	body := repoFile(t, "deploy/manifests/deployment.yaml")
	marker := "            - name: UI_TOKEN"
	start := strings.Index(body, marker)
	if start < 0 {
		t.Fatal("reference deployment must configure UI_TOKEN")
	}
	block := body[start:]
	if end := strings.Index(block[len(marker):], "\n            - name:"); end >= 0 {
		block = block[:len(marker)+end]
	}
	for _, required := range []string{"valueFrom:", "secretKeyRef:", "name: ecs-phoenix-ext", "key: ui-token"} {
		if !strings.Contains(block, required) {
			t.Fatalf("UI_TOKEN entry missing %q", required)
		}
	}
	if strings.Contains(block, "optional: true") {
		t.Fatal("reference deployment must not make the UI token Secret optional")
	}
	if strings.Contains(body, "- name: ALLOW_ANONYMOUS_READ") {
		t.Fatal("reference deployment must not enable anonymous development mode")
	}
}

func TestGrantsDoNotUseTablePrefixWildcard(t *testing.T) {
	for _, rel := range []string{"README.md", "deploy/grants.sql"} {
		for _, line := range strings.Split(repoFile(t, rel), "\n") {
			upper := strings.ToUpper(line)
			if strings.Contains(upper, "GRANT ") && strings.Contains(line, "%") && strings.Contains(line, "ext_ecs_usage") {
				t.Fatalf("%s still documents an invalid table-prefix grant: %s", rel, line)
			}
		}
	}
	grants := repoFile(t, "deploy/grants.sql")
	if !strings.Contains(grants, "ON ecs_usage.*") {
		t.Fatal("dedicated schema grant missing")
	}
	if !strings.Contains(grants, "ext_ecs_usage_namespace_state") {
		t.Fatal("maintenance list must include tables added by later migrations")
	}
	if strings.Contains(grants, "ON phoenix.*") {
		t.Fatal("must not grant the shared Phoenix schema")
	}
}
