package chart

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"golang.org/x/crypto/bcrypt"
)

// find decodes the object of a kind and name among the rendered objects
// into out, and reports whether it is there.
func find(t *testing.T, objs []map[string]any, kind, name string, out any) bool {
	t.Helper()
	for _, o := range objs {
		if o["kind"] != kind || o["metadata"].(map[string]any)["name"] != name {
			continue
		}
		raw, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatal(err)
		}
		return true
	}
	return false
}

func rules(t *testing.T, objs []map[string]any, role string) []string {
	t.Helper()
	var r rbacv1.Role
	if !find(t, objs, "Role", role, &r) {
		t.Fatalf("no Role %s", role)
	}
	var out []string
	for _, rule := range r.Rules {
		out = append(out, strings.Join(rule.APIGroups, ",")+"/"+strings.Join(rule.Resources, ",")+":"+strings.Join(rule.Verbs, ",")+
			strings.Join(rule.ResourceNames, ","))
	}
	return out
}

// The node agent has the socket of the node's containerd, which is as much as
// root on the node. Everything else it is given is the least it needs: no
// host network or processes, no root user, no capabilities, no port, a
// read-only root, and the rights to read Sandboxes, pods and
// SandboxSnapshots and to write only the last.
func TestTheNodeAgentHasTheLeastRights(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "")
			var ds appsv1.DaemonSet
			if !find(t, objs, "DaemonSet", release+"-agent", &ds) {
				t.Fatal("no node agent")
			}
			p := ds.Spec.Template.Spec
			if p.HostNetwork || p.HostPID || p.HostIPC || p.ServiceAccountName != release+"-agent" {
				t.Errorf("pod: host network %v, pid %v, ipc %v, account %q", p.HostNetwork, p.HostPID, p.HostIPC, p.ServiceAccountName)
			}
			sc := p.SecurityContext
			if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot || sc.RunAsUser == nil || *sc.RunAsUser != 65532 ||
				!slices.Equal(sc.SupplementalGroups, []int64{0}) || sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
				t.Errorf("pod security: %+v", sc)
			}
			if len(p.Containers) != 1 || len(p.InitContainers) != 0 {
				t.Fatalf("containers: %d, init %d", len(p.Containers), len(p.InitContainers))
			}
			c := p.Containers[0]
			cs := c.SecurityContext
			if cs == nil || cs.Privileged != nil || cs.AllowPrivilegeEscalation == nil || *cs.AllowPrivilegeEscalation ||
				cs.ReadOnlyRootFilesystem == nil || !*cs.ReadOnlyRootFilesystem || cs.Capabilities == nil ||
				!slices.Equal(cs.Capabilities.Drop, []corev1.Capability{"ALL"}) || len(cs.Capabilities.Add) != 0 {
				t.Errorf("container security: %+v", cs)
			}
			if len(c.Ports) != 0 || c.ReadinessProbe != nil || c.LivenessProbe != nil {
				t.Errorf("the agent listens: ports %v", c.Ports)
			}
			var host []string
			for _, v := range p.Volumes {
				switch {
				case v.HostPath != nil:
					host = append(host, v.HostPath.Path+" "+string(*v.HostPath.Type))
				case v.EmptyDir == nil:
					t.Errorf("volume %s: %+v", v.Name, v.VolumeSource)
				}
			}
			if !slices.Equal(host, []string{"/run/containerd/containerd.sock Socket"}) {
				t.Errorf("from the node: %v, want the socket of containerd alone", host)
			}
			want := []string{
				"boxfork.dev/sandboxsnapshots:get,list,watch,update",
				"boxfork.dev/sandboxsnapshots/status:update",
				"boxfork.dev/sandboxes:get",
				"/pods:get",
			}
			if got := rules(t, objs, release+"-agent"); !slices.Equal(got, want) {
				t.Errorf("rights: %v, want %v", got, want)
			}
			a := args(objs, release+"-agent")
			for _, w := range []string{"agent", "--release=" + release, "--node=$(NODE_NAME)", "--registry=localhost:30500",
				"--registry-endpoint=http://" + release + "-registry." + systemNamespace + ".svc:5000"} {
				if !slices.Contains(a, w) {
					t.Errorf("agent arguments %v lack %s", a, w)
				}
			}
		})
	}
}

// A sandbox writes at most a limit of disk, and a snapshot holds at most a
// limit of bytes, which the agent's temporary folder holds twice: the agent
// saves two snapshots at once. A larger one fails its save; it does not get
// the agent evicted.
func TestTheLimitsOfDisk(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "")
			if a := args(objs, release+"-operator"); !slices.Contains(a, "--sandbox-ephemeral-storage=10Gi") {
				t.Errorf("operator arguments: %v", a)
			}
			if a := args(objs, release+"-agent"); !slices.Contains(a, "--max-size=4Gi") {
				t.Errorf("agent arguments: %v", a)
			}
			var ds appsv1.DaemonSet
			find(t, objs, "DaemonSet", release+"-agent", &ds)
			var temp *resource.Quantity
			for _, v := range ds.Spec.Template.Spec.Volumes {
				if v.Name == "tmp" && v.EmptyDir != nil {
					temp = v.EmptyDir.SizeLimit
				}
			}
			max := resource.MustParse("4Gi")
			max.Add(max)
			if temp == nil || temp.Cmp(max) < 0 {
				t.Errorf("the agent's temporary folder, %v, holds less than two snapshots of the largest size", temp)
			}
		})
	}
}

// The agent fetches a layer the node no longer keeps from the registry of
// the image. It connects to no address of the cluster's ranges, nor of the
// metadata services, the sandboxes' blocked addresses; a registry inside
// the network is allowed by its name.
func TestTheAgentFetchesNoLayerFromTheCluster(t *testing.T) {
	values := `networkPolicy: {podCIDRs: [10.244.0.0/16], serviceCIDRs: [10.96.0.0/16], nodeCIDRs: ["172.18.0.0/16", "fc00:f853::/64"]}
snapshots:
  agent: {originAllow: [registry.corp.example, "10.1.2.3"]}
`
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			a := args(r.render(t, values), release+"-agent")
			var deny, allow string
			for _, x := range a {
				if v, ok := strings.CutPrefix(x, "--origin-deny="); ok {
					deny = v
				}
				if v, ok := strings.CutPrefix(x, "--origin-allow="); ok {
					allow = v
				}
			}
			for _, want := range []string{"169.254.0.0/16", "168.63.129.16/32", "100.100.100.200/32", "fd00:ec2::254/128",
				"10.244.0.0/16", "10.96.0.0/16", "172.18.0.0/16", "fc00:f853::/64"} {
				if !slices.Contains(strings.Split(deny, ","), want) {
					t.Errorf("--origin-deny=%s lacks %s", deny, want)
				}
			}
			if allow != "registry.corp.example,10.1.2.3" {
				t.Errorf("--origin-allow=%s", allow)
			}
		})
	}
}

// systemNamespace is where the chart runs the node agent and the registry.
const systemNamespace = namespace + "-" + release + "-system"

// namespaceOf is the namespace an object goes to: its own, or the release's.
func namespaceOf(o map[string]any) string {
	if ns, ok := o["metadata"].(map[string]any)["namespace"].(string); ok && ns != "" {
		return ns
	}
	return namespace
}

// The node agent has the socket of containerd, which is root on the node.
// The API service may run commands in each pod of its namespace, so the
// agent, and the registry with it, run in a namespace of their own, where
// no right of the API service reaches. That namespace lets in pods with a
// hostPath: the agent's.
func TestTheAgentAndTheRegistryAreOutOfTheAPIsReach(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "")
			var ns corev1.Namespace
			if !find(t, objs, "Namespace", systemNamespace, &ns) || ns.Labels["pod-security.kubernetes.io/enforce"] != "privileged" {
				t.Fatalf("no namespace %s for the agent, labelled privileged: %+v", systemNamespace, ns.ObjectMeta)
			}
			system := map[string]bool{}
			for _, o := range objs {
				kind, name := o["kind"].(string), o["metadata"].(map[string]any)["name"].(string)
				if kind == "Namespace" {
					continue
				}
				in := namespaceOf(o)
				switch {
				case name == release+"-agent" && (kind == "Role" || kind == "RoleBinding"),
					name == release+"-registry-pull":
					// The agent's rights are on the SandboxSnapshots, and the
					// kubelet pulls with a Secret of the pod's namespace.
					if in != namespace {
						t.Errorf("%s %s is in %s, want %s", kind, name, in, namespace)
					}
				case strings.HasPrefix(name, release+"-agent"), strings.HasPrefix(name, release+"-registry"):
					if in != systemNamespace {
						t.Errorf("%s %s is in %s, want %s", kind, name, in, systemNamespace)
					}
				}
				system[in] = system[in] || (kind == "DaemonSet" && in == systemNamespace)
			}
			var bind rbacv1.RoleBinding
			find(t, objs, "RoleBinding", release+"-agent", &bind)
			if len(bind.Subjects) != 1 || bind.Subjects[0].Name != release+"-agent" || bind.Subjects[0].Namespace != systemNamespace {
				t.Errorf("the agent's rights go to %+v", bind.Subjects)
			}
			// Each right of the API service is in the release's namespace.
			for _, o := range objs {
				if o["kind"] != "RoleBinding" {
					continue
				}
				var b rbacv1.RoleBinding
				find(t, objs, "RoleBinding", o["metadata"].(map[string]any)["name"].(string), &b)
				for _, s := range b.Subjects {
					if s.Name == release+"-api" && namespaceOf(o) != namespace {
						t.Errorf("the API service has rights in %s", namespaceOf(o))
					}
				}
			}
			a := args(objs, release+"-agent")
			for _, w := range []string{"--namespace=" + namespace, "--registry-endpoint=http://" + release + "-registry." + systemNamespace + ".svc:5000"} {
				if !slices.Contains(a, w) {
					t.Errorf("agent arguments %v lack %s", a, w)
				}
			}
		})
	}
}

// The release's namespace holds the sandboxes, and the operator, which may
// make pods there. Pod Security admits only pods of the baseline level
// there, so no pod of it has a hostPath, privileges or the node's network.
// The chart refuses a namespace without that label, when it can see it, and
// the operator checks it at its start, also where the chart could not see
// the namespace: helm template, or helm install --create-namespace.
func TestTheReleasesNamespaceMustRefusePrivilegedPods(t *testing.T) {
	for _, r := range renderers() {
		for values, want := range map[string]string{"": "--pod-security-check=true", "operator: {podSecurityCheck: false}": "--pod-security-check=false"} {
			if a := args(r.render(t, values), release+"-operator"); !slices.Contains(a, want) {
				t.Errorf("%s, values %q: operator arguments %v lack %s", r.name, values, a, want)
			}
		}
	}
	nsWith := func(labels map[string]any) map[string]map[string]any {
		return map[string]map[string]any{"Namespace/" + namespace: {"metadata": map[string]any{"name": namespace, "labels": labels}}}
	}
	for name, c := range map[string]struct {
		cluster map[string]map[string]any
		ok      bool
	}{
		"not seen, as by helm template": {nil, true},
		"baseline":                      {nsWith(map[string]any{"pod-security.kubernetes.io/enforce": "baseline"}), true},
		"no label":                      {nsWith(nil), false},
		"privileged":                    {nsWith(map[string]any{"pod-security.kubernetes.io/enforce": "privileged"}), false},
		// Sandboxes run as root, which restricted refuses.
		"restricted": {nsWith(map[string]any{"pod-security.kubernetes.io/enforce": "restricted"}), false},
	} {
		_, err := renderGoIn(t, "", c.cluster)
		if c.ok != (err == nil) {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && !strings.Contains(err.Error(), "pod-security.kubernetes.io/enforce=baseline") {
			t.Errorf("%s: the error does not say what to do: %v", name, err)
		}
	}
}

// The chart's registry has one login: the agent pushes with it, the nodes
// pull with it, and the registry checks it against its hash.
func TestTheRegistryHasOneLogin(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "")
			var login, pull corev1.Secret
			if !find(t, objs, "Secret", release+"-registry-login", &login) || !find(t, objs, "Secret", release+"-registry-pull", &pull) {
				t.Fatal("no Secrets of the registry")
			}
			user, pass := string(login.Data["username"]), string(login.Data["password"])
			if user == "" || len(pass) < 32 {
				t.Fatalf("login %q with a password of %d characters", user, len(pass))
			}
			name, hash, _ := strings.Cut(string(login.Data["htpasswd"]), ":")
			if name != user || bcrypt.CompareHashAndPassword([]byte(hash), []byte(pass)) != nil {
				t.Errorf("the hash is not of the login: %q", login.Data["htpasswd"])
			}
			if pull.Type != corev1.SecretTypeDockerConfigJson {
				t.Errorf("pull secret type %q", pull.Type)
			}
			var cfg struct {
				Auths map[string]struct{ Username, Password, Auth string } `json:"auths"`
			}
			if err := json.Unmarshal(pull.Data[corev1.DockerConfigJsonKey], &cfg); err != nil {
				t.Fatal(err)
			}
			a := cfg.Auths["localhost:30500"]
			if len(cfg.Auths) != 1 || a.Username != user || a.Password != pass || a.Auth != base64.StdEncoding.EncodeToString([]byte(user+":"+pass)) {
				t.Errorf("pull login: %+v", cfg.Auths)
			}

			var reg appsv1.Deployment
			if !find(t, objs, "Deployment", release+"-registry", &reg) {
				t.Fatal("no registry")
			}
			env := map[string]string{}
			for _, e := range reg.Spec.Template.Spec.Containers[0].Env {
				env[e.Name] = e.Value
			}
			if env["REGISTRY_AUTH"] != "htpasswd" || env["REGISTRY_STORAGE_DELETE_ENABLED"] != "true" {
				t.Errorf("registry settings: %v", env)
			}
			var svc corev1.Service
			if !find(t, objs, "Service", release+"-registry", &svc) || svc.Spec.Type != corev1.ServiceTypeNodePort || svc.Spec.Ports[0].NodePort != 30500 {
				t.Errorf("registry service: %+v", svc.Spec)
			}
			if a := args(objs, release+"-operator"); !slices.Contains(a, "--image-pull-secret="+release+"-registry-pull") {
				t.Errorf("operator arguments: %v", a)
			}
			if a := args(objs, release+"-api"); !slices.Contains(a, "--snapshots") {
				t.Errorf("API arguments: %v", a)
			}
			if got := rules(t, objs, release+"-api"); !slices.Contains(got, "boxfork.dev/sandboxsnapshots:get,create,delete") {
				t.Errorf("API rights: %v", got)
			}
		})
	}
}

// With snapshots off there is no agent, no registry, and no right to them.
func TestSnapshotsOff(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "snapshots: {enabled: false}")
			for _, o := range objs {
				name := o["metadata"].(map[string]any)["name"].(string)
				if strings.Contains(name, "agent") || strings.Contains(name, "registry") {
					t.Errorf("%s %s", o["kind"], name)
				}
			}
			for _, a := range append(args(objs, release+"-api"), args(objs, release+"-operator")...) {
				if a == "--snapshots" || strings.HasPrefix(a, "--image-pull-secret") {
					t.Errorf("argument %s", a)
				}
			}
			for _, rule := range rules(t, objs, release+"-api") {
				if strings.Contains(rule, "sandboxsnapshots") {
					t.Errorf("API right %s", rule)
				}
			}
		})
	}
}

// A registry of your own: the chart runs none, and the agent and the pods
// use the one named, with the Secrets named.
func TestARegistryOfYourOwn(t *testing.T) {
	values := `snapshots:
  registry: {create: false, pull: registry.example.com/boxfork, loginSecret: my-login, pullSecret: my-pull}
`
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, values)
			for _, o := range objs {
				if name := o["metadata"].(map[string]any)["name"].(string); strings.Contains(name, "registry") {
					t.Errorf("%s %s", o["kind"], name)
				}
			}
			a := args(objs, release+"-agent")
			if !slices.Contains(a, "--registry=registry.example.com/boxfork") || !slices.Contains(a, "--registry-endpoint=") {
				t.Errorf("agent arguments: %v", a)
			}
			var ds appsv1.DaemonSet
			find(t, objs, "DaemonSet", release+"-agent", &ds)
			var from []string
			for _, e := range ds.Spec.Template.Spec.Containers[0].Env {
				if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
					from = append(from, e.Name+"="+e.ValueFrom.SecretKeyRef.Name+"/"+e.ValueFrom.SecretKeyRef.Key)
				}
			}
			if !slices.Equal(from, []string{"BOXFORK_REGISTRY_USERNAME=my-login/username", "BOXFORK_REGISTRY_PASSWORD=my-login/password"}) {
				t.Errorf("agent login: %v", from)
			}
			if a := args(objs, release+"-operator"); !slices.Contains(a, "--image-pull-secret=my-pull") {
				t.Errorf("operator arguments: %v", a)
			}
		})
	}
}
