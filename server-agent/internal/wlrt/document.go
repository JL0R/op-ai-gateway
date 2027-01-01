// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import "encoding/json"

// Document is the gateway's workload document (GET
// /api/agent/v1/workload-config and the workload_config WS frame, same JSON):
// the router endpoint the agent serves and the desired containers.
type Document struct {
	ETag        string          `json:"etag"`
	RouterPort  int             `json:"router_port"`
	RouterToken string          `json:"router_token"`
	Containers  []ContainerSpec `json:"containers"`
	// IsolationPolicy is the server's isolation policy in the portal:
	// IsolationVM = every container must run in a VM (with the local
	// workload_require_vm the stricter side wins); "" or IsolationContainer
	// = each container's own isolation; any other value counts as
	// IsolationVM (fail closed).
	IsolationPolicy string `json:"isolation_policy,omitempty"`
	// HeldImages are the image references the gateway wants kept on this
	// host beyond the containers' own: Reason "next" (the image a pending
	// change will run) or "rollback" (the previous one).
	HeldImages []HeldImage `json:"held_images,omitempty"`
	// ImageNames are the storage image names of the containers' images, for
	// the allowlist verdicts in the image status.
	ImageNames []string `json:"image_names,omitempty"`
}

// HeldImage is one image reference kept on the host and why.
type HeldImage struct {
	Image  string `json:"image"`
	Reason string `json:"reason"` // "next" | "rollback"
}

// Applier is what the agent drives with the held document: Apply reconciles
// the containers to doc (the agent calls it only when the document changed or
// has not been applied yet), Close stops the runtime on shutdown. *Runtime
// implements it.
type Applier interface {
	Apply(doc Document)
	Close()
}

// parseDocument decodes raw and normalizes nil containers, lists and maps to
// non-nil so a re-marshal writes [] and {} rather than null.
func parseDocument(raw []byte) (Document, error) {
	var doc Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Document{}, err
	}
	if doc.Containers == nil {
		doc.Containers = []ContainerSpec{}
	}
	for i := range doc.Containers {
		c := &doc.Containers[i]
		c.normalizeAgent()
		if c.Args == nil {
			c.Args = []string{}
		}
		if c.Env == nil {
			c.Env = map[string]string{}
		}
		if c.Secrets == nil {
			c.Secrets = map[string]string{}
		}
	}
	return doc, nil
}

func marshalDocument(doc Document) ([]byte, error) { return json.Marshal(doc) }
