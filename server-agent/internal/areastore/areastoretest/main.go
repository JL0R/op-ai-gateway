// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command areastoretest serves one file area over plaintext HTTP on loopback,
// with up to three keys given as flags. It exists for the gateway's contract
// test, which builds and runs it against the gateway's area client.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"net"
	"net/http"
	"op-ai-server-agent/internal/areastore"
	"op-ai-server-agent/internal/transfer"
	"os"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "areastoretest:", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", "127.0.0.1:0", "loopback listen address")
	dir := flag.String("dir", "", "areas directory")
	area := flag.String("area", "", "area id (far_ + 32 hex)")
	adminKey := flag.String("admin-key", "", "admin secret")
	rwKey := flag.String("rw-key", "", "rw secret")
	roKey := flag.String("ro-key", "", "ro secret")
	quota := flag.Int64("quota", 0, "area quota in bytes (0 = unlimited)")
	heartbeat := flag.Duration("heartbeat", areastore.DefaultHeartbeat, "subscribe stream heartbeat")
	offset := flag.Duration("clock-offset", 0, "shift the server clock (negative: the past), so a test can age chunks without waiting")
	exclusive := flag.Bool("exclusive", false, "serve the area as exclusive: every append needs the current lease epoch")
	flag.Parse()

	if *dir == "" || !areastore.ValidAreaID(*area) {
		return fmt.Errorf("-dir and a valid -area are required")
	}
	host, _, err := net.SplitHostPort(*addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("-addr must be a loopback address")
	}
	grant := transfer.AreaGrant{AreaID: *area, QuotaBytes: *quota, Exclusive: *exclusive}
	for _, k := range []struct{ secret, access string }{{*adminKey, "admin"}, {*rwKey, "rw"}, {*roKey, "ro"}} {
		if k.secret == "" {
			continue
		}
		sum := sha256.Sum256([]byte(k.secret))
		grant.Keys = append(grant.Keys, transfer.AreaKey{SecretSHA256: hex.EncodeToString(sum[:]), Access: k.access})
	}
	svc := areastore.New(*dir, func() time.Time { return time.Now().Add(*offset) })
	defer svc.Close()
	svc.SetHeartbeat(*heartbeat)
	svc.Apply(transfer.Document{Storage: &transfer.StorageSection{Areas: []transfer.AreaGrant{grant}}})

	lis, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	// The chosen address, so a caller that passed port 0 can find it.
	fmt.Println("listening on", lis.Addr())
	srv := &http.Server{Handler: svc.Handler(), ReadHeaderTimeout: 10 * time.Second}
	return srv.Serve(lis)
}
