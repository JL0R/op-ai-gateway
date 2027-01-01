// Package images is the workload runtime's image store: it imports the
// images the agent staged from the gateway's image catalog into the local
// Docker daemon (classic or containerd image store) or the VM disk source,
// checks their identity after the import, and collects them once nothing
// names them any more (Workload Images, spec §5.6).
package images
