package chart

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

const joinValues = `join:
  control: https://control.example.com:7443
  clusterName: gpu-eu
  labels: {region: europe-west4, cloud: gcp, zone: 4}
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
