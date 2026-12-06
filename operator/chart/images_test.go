package chart

import (
	"regexp"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
)

// With no image values, the chart runs the images of a release: the
// operator and the helper from GHCR, each with the version of the chart's
// appVersion as its tag. A user who runs `helm install` with no image
// names gets images that exist and that belong to one release.
func TestTheDefaultImagesAreThoseOfTheRelease(t *testing.T) {
	var meta struct {
		AppVersion string `json:"appVersion"`
	}
	read(t, "Chart.yaml", &meta)
	if !regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`).MatchString(meta.AppVersion) {
		t.Fatalf("appVersion %q of Chart.yaml is not a released version MAJOR.MINOR.PATCH", meta.AppVersion)
	}
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "")
			for _, name := range []string{release + "-operator", release + "-api"} {
				var d appsv1.Deployment
				if !find(t, objs, "Deployment", name, &d) {
					t.Fatalf("no Deployment %s", name)
				}
				want := "ghcr.io/mvplab-ai/boxfork-operator:" + meta.AppVersion
				if got := d.Spec.Template.Spec.Containers[0].Image; got != want {
					t.Errorf("image of %s is %s; want %s", name, got, want)
				}
			}
			want := "--helper-image=ghcr.io/mvplab-ai/boxfork-helper:" + meta.AppVersion
			if a := args(objs, release+"-operator"); !slices.Contains(a, want) {
				t.Errorf("operator arguments %v lack %s", a, want)
			}
		})
	}
}

// A user can still name other images and tags, as the proofs do with the
// images they build.
func TestImageValuesReplaceTheDefaults(t *testing.T) {
	values := "image:\n  repository: localhost/boxfork-operator\n  tag: mine\nhelperImage:\n  repository: localhost/boxfork-helper\n  tag: mine\n"
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, values)
			var d appsv1.Deployment
			if !find(t, objs, "Deployment", release+"-operator", &d) {
				t.Fatal("no Deployment of the operator")
			}
			if got := d.Spec.Template.Spec.Containers[0].Image; got != "localhost/boxfork-operator:mine" {
				t.Errorf("image of the operator is %s; want localhost/boxfork-operator:mine", got)
			}
			if a := args(objs, release+"-operator"); !slices.Contains(a, "--helper-image=localhost/boxfork-helper:mine") {
				t.Errorf("operator arguments %v lack the helper image of the values", a)
			}
		})
	}
}
