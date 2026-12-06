// Package v1alpha1 holds the boxfork.dev/v1alpha1 resources.
//
// +kubebuilder:object:generate=true
// +groupName=boxfork.dev
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

//go:generate go tool controller-gen object crd paths=./... output:crd:dir=../../chart/crds

var (
	// GroupVersion is the API group and version of the resources here.
	GroupVersion = schema.GroupVersion{Group: "boxfork.dev", Version: "v1alpha1"}

	// SchemeBuilder registers the resources with a scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds the resources to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)
