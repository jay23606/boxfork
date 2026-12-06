package chart

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

const joinValues = `join:
  control: https://control.example.com:7443
  clusterName: gpu-eu
  labels: {region: europe-west4, cloud: gcp, zone: "4"}
  tokenSecret: {name: bf-join, key: join-token}
  caSecret: {name: bf-join-ca, key: ca.pem}
`

// joinArgs are the arguments of a join among the arguments of the API
// service.
func joinArgs(args []string) []string {
	var out []string
	for _, a := range args {
		if strings.HasPrefix(a, "--join") || strings.HasPrefix(a, "--cluster-") {
			out = append(out, a)
		}
	}
	return out
}

func apiDeployment(t *testing.T, objs []map[string]any) corev1.PodSpec {
	t.Helper()
	var d appsv1.Deployment
	if !find(t, objs, "Deployment", release+"-api", &d) {
		t.Fatal("no Deployment of the API service")
	}
	return d.Spec.Template.Spec
}

// The API service joins a control service with the values of join: the
// address, the name and the labels as flags, the join token from its Secret
// through the environment, and the certificate authority from its Secret as
// a file that it cannot change.
func TestTheAPIServiceJoinsAControlService(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			spec := apiDeployment(t, r.render(t, joinValues))
			c := spec.Containers[0]
			want := []string{"--join=https://control.example.com:7443", "--cluster-name=gpu-eu",
				"--cluster-label=cloud=gcp", "--cluster-label=region=europe-west4", "--cluster-label=zone=4",
				"--join-ca=/etc/boxfork/join-ca/ca.pem"}
			if got := joinArgs(c.Args); !slices.Equal(got, want) {
				t.Errorf("join arguments %q, want %q", got, want)
			}
			var token *corev1.EnvVar
			for i, e := range c.Env {
				if e.Name == "BOXFORK_JOIN_TOKEN" {
					token = &c.Env[i]
				}
			}
			if token == nil || token.Value != "" || token.ValueFrom == nil || token.ValueFrom.SecretKeyRef == nil ||
				token.ValueFrom.SecretKeyRef.Name != "bf-join" || token.ValueFrom.SecretKeyRef.Key != "join-token" {
				t.Errorf("the join token comes from %+v, want the key join-token of the Secret bf-join", token)
			}
			var mount *corev1.VolumeMount
			for i, m := range c.VolumeMounts {
				if m.MountPath == "/etc/boxfork/join-ca" {
					mount = &c.VolumeMounts[i]
				}
			}
			if mount == nil || !mount.ReadOnly {
				t.Fatalf("the certificate authority is mounted as %+v, want read-only at /etc/boxfork/join-ca", mount)
			}
			var vol *corev1.Volume
			for i, v := range spec.Volumes {
				if v.Name == mount.Name {
					vol = &spec.Volumes[i]
				}
			}
			if vol == nil || vol.Secret == nil || vol.Secret.SecretName != "bf-join-ca" {
				t.Errorf("the volume of the certificate authority is %+v, want the Secret bf-join-ca", vol)
			}
		})
	}
}

// Without join.control, the API service joins nothing: no join argument,
// no join token, no certificate authority, whatever the other join values.
func TestNoJoinWithoutAControlService(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			for _, values := range []string{"", strings.Replace(joinValues, "control: https://control.example.com:7443", `control: ""`, 1)} {
				spec := apiDeployment(t, r.render(t, values))
				c := spec.Containers[0]
				if got := joinArgs(c.Args); len(got) != 0 {
					t.Errorf("join arguments %q", got)
				}
				for _, e := range c.Env {
					if e.Name == "BOXFORK_JOIN_TOKEN" {
						t.Errorf("the environment has %+v", e)
					}
				}
				if len(spec.Volumes) != 1 || len(c.VolumeMounts) != 1 {
					t.Errorf("volumes %+v, mounts %+v: want the state only", spec.Volumes, c.VolumeMounts)
				}
			}
		})
	}
}

// --join-insecure comes only from join.insecure, and the certificate
// authority only with its Secret.
func TestAJoinOverPlainHTTPMustBeAskedFor(t *testing.T) {
	plain := "join: {control: http://10.0.0.5:7080, clusterName: a, tokenSecret: {name: bf-join}}\n"
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			if got := joinArgs(apiDeployment(t, r.render(t, plain)).Containers[0].Args); !slices.Equal(got, []string{"--join=http://10.0.0.5:7080", "--cluster-name=a"}) {
				t.Errorf("join arguments %q", got)
			}
			insecure := strings.Replace(plain, "clusterName: a,", "clusterName: a, insecure: true,", 1)
			if got := joinArgs(apiDeployment(t, r.render(t, insecure)).Containers[0].Args); !slices.Contains(got, "--join-insecure") {
				t.Errorf("join arguments %q, want --join-insecure", got)
			}
		})
	}
}

// A join needs the name of the cluster and the Secret of its token. The
// chart refuses to render without them.
func TestAJoinNeedsItsNameAndItsToken(t *testing.T) {
	for _, c := range []struct{ values, want string }{
		{"join: {control: https://c.example.com, tokenSecret: {name: bf-join}}", "join.clusterName is required"},
		{"join: {control: https://c.example.com, clusterName: a}", "join.tokenSecret.name is required"},
	} {
		if _, err := renderGoIn(t, c.values, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("text/template with %s: %v, want %q", c.values, err, c.want)
		}
		if _, err := exec.LookPath("helm"); err != nil {
			continue
		}
		file := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(file, []byte(c.values), 0o600); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		cmd := exec.Command("helm", "template", release, ".", "--namespace", namespace, "-f", file)
		cmd.Stderr = &stderr
		if err := cmd.Run(); err == nil || !strings.Contains(stderr.String(), c.want) {
			t.Errorf("helm template with %s: %v %s, want %q", c.values, err, stderr.String(), c.want)
		}
	}
}

// The join opens connections from the API service out to the control
// service, and nothing comes in through them that a network policy sees.
// So the join changes no network policy: the policy of the API service
// still holds back nothing that goes out, and lets in nothing more.
func TestTheJoinChangesNoNetworkPolicy(t *testing.T) {
	ranges := `networkPolicy:
  podCIDRs: [10.244.0.0/16]
  serviceCIDRs: [10.96.0.0/16]
  nodeCIDRs: [10.89.0.0/24]
`
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			without := policies(t, r.render(t, ranges))
			with := policies(t, r.render(t, ranges+joinValues))
			if !reflect.DeepEqual(with, without) {
				t.Errorf("with a join, the network policies are\n%+v\nwithout:\n%+v", with, without)
			}
			if api := with[release+"-api"]; !slices.Equal(api.Spec.PolicyTypes, ingressOnly) || len(api.Spec.Egress) != 0 {
				t.Errorf("the policy of the API service limits what goes out: %+v", api.Spec)
			}
		})
	}
}

// upgrades are the helm upgrade commands of the docs, by file, each as the
// values it gives with --set.
func upgrades(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, file := range []string{"../../docs/clusters.md", "../../docs/install.md"} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.ReplaceAll(string(raw), "\\\n", " "), "\n")
		for i, line := range lines {
			if !strings.Contains(line, "helm upgrade") {
				continue
			}
			fields := strings.Fields(line)
			sets := []string{}
			for j, f := range fields {
				if f == "--set" && j+1 < len(fields) {
					sets = append(sets, fields[j+1])
				}
			}
			out[fmt.Sprintf("%s:%d", filepath.Base(file), i+1)] = sets
		}
	}
	if len(out) < 2 {
		t.Fatalf("the docs have %d helm upgrade commands, want one in clusters.md and one in install.md", len(out))
	}
	return out
}

// setValues are the values of --set flags as a values file, typed as Helm
// types them: true and false as booleans, a whole number as a number.
func setValues(t *testing.T, sets []string) string {
	t.Helper()
	root := map[string]any{}
	for _, s := range sets {
		key, val, _ := strings.Cut(s, "=")
		path := strings.Split(key, ".")
		m := root
		for _, k := range path[:len(path)-1] {
			next, ok := m[k].(map[string]any)
			if !ok {
				next = map[string]any{}
				m[k] = next
			}
			m = next
		}
		var v any = val
		if n, err := strconv.ParseInt(val, 10, 64); err == nil && (val == "0" || val[0] != '0') {
			v = n
		} else if val == "true" || val == "false" {
			v = val == "true"
		}
		m[path[len(path)-1]] = v
	}
	out, err := yaml.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// A release installed before the chart had join.* has none of those values,
// and helm upgrade --reuse-values keeps the values of the release: the
// defaults in values.yaml of this chart are not there. Each helm upgrade
// command of the docs must still render the join it asks for, with the
// defaults of values.yaml for what it does not give. An upgrade with no join
// value must render too. Helm renders the templates and NOTES.txt here as
// helm upgrade does, with the values of the old release as those of the chart.
func TestTheDocsUpgradeAReleaseFromBeforeTheJoin(t *testing.T) {
	var old map[string]any
	read(t, "values.yaml", &old)
	delete(old, "join")
	oldYAML, err := yaml.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	cmds := upgrades(t)
	cmds["no join value"] = nil
	for name, sets := range cmds {
		t.Run(name, func(t *testing.T) {
			given := map[string]string{}
			for _, s := range sets {
				k, v, _ := strings.Cut(s, "=")
				given[k] = v
			}
			check := func(t *testing.T, objs []map[string]any) {
				c := apiDeployment(t, objs).Containers[0]
				var want []string
				if control := given["join.control"]; control != "" {
					want = append(want, "--join="+control, "--cluster-name="+given["join.clusterName"])
					var labels []string
					for k, v := range given {
						if l, ok := strings.CutPrefix(k, "join.labels."); ok {
							labels = append(labels, "--cluster-label="+l+"="+v)
						}
					}
					slices.Sort(labels)
					want = append(want, labels...)
					if given["join.caSecret.name"] != "" {
						want = append(want, "--join-ca=/etc/boxfork/join-ca/ca.crt")
					}
				}
				if got := joinArgs(c.Args); !slices.Equal(got, want) {
					t.Errorf("join arguments %q, want %q", got, want)
				}
				var ref *corev1.SecretKeySelector
				for _, e := range c.Env {
					if e.Name == "BOXFORK_JOIN_TOKEN" && e.ValueFrom != nil {
						ref = e.ValueFrom.SecretKeyRef
					}
				}
				switch name := given["join.tokenSecret.name"]; {
				case name == "" && ref != nil:
					t.Errorf("the join token comes from %+v, want no join token", ref)
				case name != "" && (ref == nil || ref.Name != name || ref.Key != "token"):
					t.Errorf("the join token comes from %+v, want the key token of the Secret %s", ref, name)
				}
			}

			objs, err := renderGoOver(t, old, setValues(t, sets), nil)
			if err != nil {
				t.Fatalf("text/template: %v", err)
			}
			check(t, objs)

			if _, err := exec.LookPath("helm"); err != nil {
				return
			}
			dir := t.TempDir()
			if err := os.CopyFS(dir, os.DirFS(".")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "values.yaml"), oldYAML, 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{release, dir, "--namespace", namespace}
			for _, s := range sets {
				args = append(args, "--set", s)
			}
			var stderr bytes.Buffer
			cmd := exec.Command("helm", append([]string{"template"}, args...)...)
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("helm template: %v\n%s", err, stderr.String())
			}
			check(t, objects(t, string(out)))
			stderr.Reset()
			cmd = exec.Command("helm", append([]string{"install", "--dry-run=client"}, args...)...)
			cmd.Env = append(os.Environ(), "KUBECONFIG="+filepath.Join(dir, "no-kubeconfig"))
			cmd.Stderr = &stderr
			if out, err = cmd.Output(); err != nil {
				t.Fatalf("helm install --dry-run=client, which renders NOTES.txt: %v\n%s", err, stderr.String())
			}
			if control := given["join.control"]; control != "" && !strings.Contains(string(out), "joins the control service at "+control) {
				t.Errorf("the notes do not tell of the join to %s:\n%s", control, out)
			}
		})
	}
}

// YAML reads an unquoted 1000000, 1.10, 012 or yes as a number or a
// boolean, and the template would print it as 1e+06, 1.1, 10 or true: not
// the label of the join token, so the control service would refuse each
// Hello. A key such as on or off becomes true or false the same way. The
// chart refuses to render such a label, and tells how to give it.
func TestALabelThatIsNotAStringIsRefused(t *testing.T) {
	const base = "join: {control: https://c.example.com, clusterName: a, tokenSecret: {name: bf-join}, labels: {%s}}"
	for _, label := range []string{"zone: 1000000", "ver: 1.10", "rack: 012", "on: yes", "off: aws"} {
		values := fmt.Sprintf(base, label)
		const want = "put the key and the value in quotes"
		if _, err := renderGoIn(t, values, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("text/template with %s: %v, want %q", label, err, want)
		}
		if _, err := exec.LookPath("helm"); err != nil {
			continue
		}
		file := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(file, []byte(values), 0o600); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		cmd := exec.Command("helm", "template", release, ".", "--namespace", namespace, "-f", file)
		cmd.Stderr = &stderr
		if err := cmd.Run(); err == nil || !strings.Contains(stderr.String(), want) {
			t.Errorf("helm template with %s: %v %s, want %q", label, err, stderr.String(), want)
		}
	}
	// Quoted, each is the label as written.
	quoted := fmt.Sprintf(base, `zone: "1000000", ver: "1.10", rack: "012", "on": "yes"`)
	for _, r := range renderers() {
		got := joinArgs(apiDeployment(t, r.render(t, quoted)).Containers[0].Args)
		want := []string{"--join=https://c.example.com", "--cluster-name=a",
			"--cluster-label=on=yes", "--cluster-label=rack=012", "--cluster-label=ver=1.10", "--cluster-label=zone=1000000"}
		if !slices.Equal(got, want) {
			t.Errorf("%s: join arguments %q, want %q", r.name, got, want)
		}
	}
}
