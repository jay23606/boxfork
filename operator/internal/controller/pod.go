// Package controller reconciles each Sandbox into exactly one pod, and the
// pod's state back into the Sandbox's status.
package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"boxfork/internal/guest"
	"boxfork/operator/api/v1alpha1"
)

const (
	helperVolume = "boxfork-helper"
	shmVolume    = "boxfork-shm"
	// helperUser is who the init container runs as. It only copies a file
	// into an empty directory.
	helperUser int64 = 65532
	// gracePeriod is how long a sandbox's processes get to end when its
	// Sandbox is deleted. The helper's init ends at once.
	gracePeriod int64 = 10
)

// podFor is the pod a Sandbox runs as. helperImage is an image that, run with
// HelperDir mounted, copies the boxfork helper to guest.Path. pullSecret,
// when set, is the secret the kubelet logs in to the registry of snapshots
// with. disk, when not zero, is the most the sandbox writes to its disk.
func podFor(sb *v1alpha1.Sandbox, helperImage, pullSecret string, disk resource.Quantity) *corev1.Pod {
	spec := sb.Spec
	command := spec.Command
	if len(command) == 0 {
		command = []string{guest.Path, "init"}
	}
	keys := make([]string, 0, len(spec.Env))
	for k := range spec.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	env := make([]corev1.EnvVar, 0, len(keys))
	for _, k := range keys {
		env = append(env, corev1.EnvVar{Name: k, Value: spec.Env[k]})
	}

	limits := corev1.ResourceList{}
	if spec.CPU != nil && !spec.CPU.IsZero() {
		limits[corev1.ResourceCPU] = spec.CPU.DeepCopy()
	}
	if spec.MemoryMB > 0 {
		limits[corev1.ResourceMemory] = *resource.NewQuantity(int64(spec.MemoryMB)<<20, resource.BinarySI)
	}
	if spec.GPUs > 0 {
		limits[v1alpha1.GPUResource] = *resource.NewQuantity(int64(spec.GPUs), resource.DecimalSI)
	}
	if !disk.IsZero() {
		limits[corev1.ResourceEphemeralStorage] = disk.DeepCopy()
	}
	// What the sandbox may use is also what the node keeps for it.
	requests := limits.DeepCopy()

	mounts := []corev1.VolumeMount{{Name: helperVolume, MountPath: v1alpha1.HelperDir}}
	volumes := []corev1.Volume{{Name: helperVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	if spec.ShmMB > 0 {
		size := resource.NewQuantity(int64(spec.ShmMB)<<20, resource.BinarySI)
		volumes = append(volumes, corev1.Volume{Name: shmVolume, VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: size},
		}})
		mounts = append(mounts, corev1.VolumeMount{Name: shmVolume, MountPath: "/dev/shm"})
	}
	for i, v := range spec.Volumes {
		name := "vol-" + strconv.Itoa(i)
		volumes = append(volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: v.Name, ReadOnly: v.ReadOnly},
		}})
		mounts = append(mounts, corev1.VolumeMount{Name: name, MountPath: v.MountPath, ReadOnly: v.ReadOnly})
	}

	var tolerations []corev1.Toleration
	if spec.GPUs > 0 {
		// GPU nodes are often tainted so that only pods asking for GPUs land
		// there.
		tolerations = []corev1.Toleration{{Key: v1alpha1.GPUResource, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
	}

	no, yes := false, true
	grace := gracePeriod
	user := helperUser
	sum := sha256.Sum256([]byte(spec.Image))
	imageHash := hex.EncodeToString(sum[:8])
	labels := map[string]string{
		v1alpha1.LabelSandbox:          sb.Name,
		v1alpha1.LabelNetwork:          string(sb.NetworkMode()),
		v1alpha1.LabelImageHash:        imageHash,
		"app.kubernetes.io/managed-by": "boxfork-operator",
	}
	var pullSecrets []corev1.LocalObjectReference
	if pullSecret != "" {
		pullSecrets = []corev1.LocalObjectReference{{Name: pullSecret}}
	}
	if rel, ok := sb.Labels[v1alpha1.LabelRelease]; ok {
		labels[v1alpha1.LabelRelease] = rel
	}
	// After a move the pod starts from the files saved on the node it left.
	image := spec.Image
	if sb.Status.Image != "" {
		image = sb.Status.Image
	}
	// The pod's name changes with each move; the host name in the sandbox
	// stays that of the Sandbox.
	var hostname string
	if len(validation.IsDNS1123Label(sb.Name)) == 0 {
		hostname = sb.Name
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sb.Pod(),
			Namespace: sb.Namespace,
			Labels:    labels,
		},
		Spec: corev1.PodSpec{
			Hostname:         hostname,
			RuntimeClassName: sb.RuntimeClass(),
			RestartPolicy:    corev1.RestartPolicyNever,
			// The sandbox runs code nobody vouched for: it gets no
			// credentials for the cluster and no addresses of its services.
			AutomountServiceAccountToken:  &no,
			EnableServiceLinks:            &no,
			TerminationGracePeriodSeconds: &grace,
			Tolerations:                   tolerations,
			ImagePullSecrets:              pullSecrets,
			// The sandboxes of one image, such as the copies of a fork, go to
			// different nodes where they can, and anywhere where not.
			TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
				MaxSkew: 1, TopologyKey: corev1.LabelHostname, WhenUnsatisfiable: corev1.ScheduleAnyway,
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{v1alpha1.LabelImageHash: imageHash}},
			}},
			// The runtime's default syscall filter for every container, as
			// on Docker. runc applies it, and so does gVisor inside the
			// sandbox (runsc's --oci-seccomp, on by default).
			SecurityContext: &corev1.PodSecurityContext{
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			InitContainers: []corev1.Container{{
				Name:            "boxfork-helper",
				Image:           helperImage,
				ImagePullPolicy: corev1.PullIfNotPresent,
				VolumeMounts:    []corev1.VolumeMount{{Name: helperVolume, MountPath: v1alpha1.HelperDir}},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser:                &user,
					RunAsNonRoot:             &yes,
					AllowPrivilegeEscalation: &no,
					ReadOnlyRootFilesystem:   &yes,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
			Containers: []corev1.Container{{
				Name:    v1alpha1.ContainerName,
				Image:   image,
				Command: command,
				// No args: the image's own CMD is not appended to the command.
				Env:          env,
				Resources:    corev1.ResourceRequirements{Limits: limits, Requests: requests},
				VolumeMounts: mounts,
				SecurityContext: &corev1.SecurityContext{
					// As on Docker: no privileges gained after the start, no
					// raw sockets to spoof with, no device nodes, no audit
					// records.
					AllowPrivilegeEscalation: &no,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"NET_RAW", "MKNOD", "AUDIT_WRITE"}},
				},
			}},
			Volumes: volumes,
		},
	}
}
