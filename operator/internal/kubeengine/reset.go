package kubeengine

// NoReset says that a sandbox on Kubernetes cannot be reset to a snapshot.
// The reset of a daemon swaps the container under the sandbox's id; on
// Kubernetes that is a new pod under the same Sandbox, which is not built
// (issue #13).
func (e *Engine) NoReset() string {
	return "a reset to a snapshot is not available on Kubernetes yet; kill the sandbox and create one from the snapshot instead"
}
