package kubeengine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"boxfork/internal/engine"
	"boxfork/operator/api/v1alpha1"
)

// A volume is a PersistentVolumeClaim. Its engine name and its labels are in
// annotations: neither has to have the form Kubernetes wants of a name or a
// label.
const (
	annotationName   = "boxfork.dev/volume-name"
	annotationLabels = "boxfork.dev/volume-labels"
)

func (e *Engine) volume(pvc *corev1.PersistentVolumeClaim) engine.Volume {
	var labels map[string]string
	json.Unmarshal([]byte(pvc.Annotations[annotationLabels]), &labels)
	return engine.Volume{Name: pvc.Annotations[annotationName], Labels: labels, CreatedAt: pvc.CreationTimestamp.Time}
}

// claim reads the claim of a volume. A claim of that object name that is not
// this volume's is no volume of the engine's.
func (e *Engine) claim(ctx context.Context, name string) (*corev1.PersistentVolumeClaim, error) {
	var pvc corev1.PersistentVolumeClaim
	if err := e.cfg.Client.Get(ctx, e.key(name), &pvc); err != nil {
		return nil, notFound(err)
	}
	if pvc.Labels[v1alpha1.LabelCreatedBy] != v1alpha1.CreatedByAPI || pvc.Annotations[annotationName] != name {
		return nil, fmt.Errorf("%w: the claim %s is not the volume %s", engine.ErrNotFound, pvc.Name, name)
	}
	return &pvc, nil
}

func (e *Engine) CreateVolume(ctx context.Context, name string, labels map[string]string) (engine.Volume, error) {
	raw, err := json.Marshal(labels)
	if err != nil {
		return engine.Volume{}, err
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: objectName(name), Namespace: e.cfg.Namespace,
			Labels:      map[string]string{v1alpha1.LabelCreatedBy: v1alpha1.CreatedByAPI},
			Annotations: map[string]string{annotationName: name, annotationLabels: string(raw)},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.PersistentVolumeAccessMode(e.cfg.VolumeAccess)},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: e.cfg.VolumeSize}},
		},
	}
	if e.cfg.StorageClass != "" {
		sc := e.cfg.StorageClass
		pvc.Spec.StorageClassName = &sc
	}
	if err := e.cfg.Client.Create(ctx, pvc); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return engine.Volume{}, engine.ErrExists
		}
		return engine.Volume{}, err
	}
	return e.volume(pvc), nil
}

func (e *Engine) Volume(ctx context.Context, name string) (engine.Volume, error) {
	pvc, err := e.claim(ctx, name)
	if err != nil {
		return engine.Volume{}, err
	}
	return e.volume(pvc), nil
}

func (e *Engine) Volumes(ctx context.Context, label string) ([]engine.Volume, error) {
	var list corev1.PersistentVolumeClaimList
	if err := e.cfg.Client.List(ctx, &list, client.InNamespace(e.cfg.Namespace),
		client.MatchingLabels{v1alpha1.LabelCreatedBy: v1alpha1.CreatedByAPI}); err != nil {
		return nil, err
	}
	key, val, _ := strings.Cut(label, "=")
	var out []engine.Volume
	for i := range list.Items {
		v := e.volume(&list.Items[i])
		if got, ok := v.Labels[key]; ok && got == val && list.Items[i].Labels[v1alpha1.LabelCreatedBy] == v1alpha1.CreatedByAPI {
			out = append(out, v)
		}
	}
	return out, nil
}

// RemoveVolume deletes a volume's claim, unless a Sandbox mounts it: a
// Sandbox that does is using it, or will be once its pod starts.
func (e *Engine) RemoveVolume(ctx context.Context, name string) error {
	pvc, err := e.claim(ctx, name)
	if err != nil {
		return err
	}
	var list v1alpha1.SandboxList
	if err := e.cfg.Client.List(ctx, &list, client.InNamespace(e.cfg.Namespace)); err != nil {
		return err
	}
	for _, sb := range list.Items {
		for _, v := range sb.Spec.Volumes {
			if v.Name == pvc.Name {
				return fmt.Errorf("%w: the Sandbox %s mounts the volume %s", engine.ErrInUse, sb.Name, name)
			}
		}
	}
	return notFound(e.cfg.Client.Delete(ctx, pvc, client.Preconditions{UID: &pvc.UID}))
}
