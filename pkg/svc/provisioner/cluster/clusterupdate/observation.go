package clusterupdate

// NodeObservation contains only measurements from the named cluster.
// Counts include stopped nodes. An empty string means the value was not observed.
type NodeObservation struct {
	ControlPlanes int32
	Workers       int32
	Stopped       int32
	// SkipCounts is for providers that expose state but have no declared topology.
	SkipCounts             bool
	TalosVersion           string
	KubernetesVersion      string
	ControlPlaneServerType string
	WorkerServerType       string
}
