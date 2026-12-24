// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"log/slog"
	"op-ai-server-agent/internal/cacheseal"
	"strings"
)

const sealedSecretPrefix = cacheseal.Prefix

const routerTokenAAD = "router_token"

// AADs bind a sealed value to its container and field, so a value moved to
// another container or field does not open.
func secretAAD(id, name string) string { return id + "/secret:" + name }
func registryAAD(id string) string     { return id + "/registry_auth" }
func volumeAAD(id, name, field string) string {
	return id + "/volume:" + name + "/" + field
}

// sealCacheSecrets returns a copy of doc whose router token, every container
// secret, registry auth and volume data key and bearer are sealed with key. The input is never mutated.
// An empty key leaves them in plaintext (the cache file is written 0600).
func sealCacheSecrets(doc Document, key []byte) (Document, error) {
	out := doc
	if len(key) == 0 {
		return out, nil
	}
	if doc.RouterToken != "" {
		s, err := cacheseal.Seal(key, routerTokenAAD, doc.RouterToken)
		if err != nil {
			return Document{}, err
		}
		out.RouterToken = s
	}
	out.Containers = make([]ContainerSpec, len(doc.Containers))
	copy(out.Containers, doc.Containers)
	for i := range out.Containers {
		if err := sealContainerSecrets(&out.Containers[i], key); err != nil {
			return Document{}, err
		}
	}
	return out, nil
}

// sealContainerSecrets seals one container's secrets (an empty value stays
// empty) and registry auth in place; c's Secrets map is replaced, never
// mutated, so the input document's map stays as it was.
func sealContainerSecrets(c *ContainerSpec, key []byte) error {
	if len(c.Secrets) > 0 {
		m := make(map[string]string, len(c.Secrets))
		for k, v := range c.Secrets {
			if v == "" {
				m[k] = v
				continue
			}
			s, err := cacheseal.Seal(key, secretAAD(c.ID, k), v)
			if err != nil {
				return err
			}
			m[k] = s
		}
		c.Secrets = m
	}
	if c.RegistryAuth != "" {
		s, err := cacheseal.Seal(key, registryAAD(c.ID), c.RegistryAuth)
		if err != nil {
			return err
		}
		c.RegistryAuth = s
	}
	return sealVolumeSecrets(c, key)
}

// sealVolumeSecrets seals every volume's data key and bearer in place; the
// Volumes slice is replaced, never mutated.
func sealVolumeSecrets(c *ContainerSpec, key []byte) error {
	if len(c.Volumes) == 0 {
		return nil
	}
	vols := make([]VolumeSpec, len(c.Volumes))
	for i, v := range c.Volumes {
		for _, f := range []struct {
			name string
			val  *string
		}{{"dek", &v.DEK}, {"secret", &v.Secret}} {
			if *f.val == "" {
				continue
			}
			s, err := cacheseal.Seal(key, volumeAAD(c.ID, v.Name, f.name), *f.val)
			if err != nil {
				return err
			}
			*f.val = s
		}
		vols[i] = v
	}
	c.Volumes = vols
	return nil
}

// openCacheSecrets reverses sealCacheSecrets on a document read from the
// cache. A value without the prefix is kept (an old or key-less plaintext
// cache). If any prefixed value cannot be opened (another or no key, a corrupt
// payload, a value moved to another container or field) ok is false and the
// caller must discard the whole cached document: applying it would start
// containers with blank secrets. It logs the container id and field name once
// per failing value, never a value.
func openCacheSecrets(doc Document, key []byte) (Document, bool) {
	ok := true
	open := func(aad, v, what, id string) string {
		if !strings.HasPrefix(v, sealedSecretPrefix) {
			return v
		}
		plain, good := cacheseal.Open(key, aad, v)
		if !good {
			slog.Warn("wlrt: cached workload secret could not be opened; discarding the cache and waiting for the gateway", "field", what, "container_id", id)
			ok = false
		}
		return plain
	}
	doc.RouterToken = open(routerTokenAAD, doc.RouterToken, "router_token", "")
	for i := range doc.Containers {
		c := &doc.Containers[i]
		for k, v := range c.Secrets {
			c.Secrets[k] = open(secretAAD(c.ID, k), v, "secret:"+k, c.ID)
		}
		c.RegistryAuth = open(registryAAD(c.ID), c.RegistryAuth, "registry_auth", c.ID)
		for j := range c.Volumes {
			v := &c.Volumes[j]
			v.DEK = open(volumeAAD(c.ID, v.Name, "dek"), v.DEK, "volume:"+v.Name+"/dek", c.ID)
			v.Secret = open(volumeAAD(c.ID, v.Name, "secret"), v.Secret, "volume:"+v.Name+"/secret", c.ID)
		}
	}
	return doc, ok
}
