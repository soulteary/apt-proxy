// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package traffic

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/soulteary/apt-proxy/internal/rankings"
)

type rankingRecorder interface {
	RecordDownload(client, pkg rankings.Attribution, n uint64)
}

type RankingObserver struct {
	store    rankingRecorder
	packages bool
	key      *[32]byte
	trusted  []netip.Prefix
}

// A nil key disables client attribution. With no trusted proxies, only the
// socket peer identifies a client.
func NewRankingObserver(store rankingRecorder, packages bool, key *[32]byte, trustedProxies []netip.Prefix) *RankingObserver {
	if store == nil || (!packages && key == nil) {
		return nil
	}
	o := &RankingObserver{store: store, packages: packages, trusted: slices.Clone(trustedProxies)}
	if key != nil {
		copied := *key
		o.key = &copied
	}
	return o
}

func (o *RankingObserver) record(r *http.Request, obs *observation, outcome Outcome, status int, n uint64) {
	var client, pkg rankings.Attribution
	if o.key != nil {
		client = rankings.Attribution{Key: ClientID(*o.key, clientAddress(r, o.trusted)), Eligible: true}
	}
	if obs.packages && obs.group.Kind == "repository" && outcome == Hit && n > 0 &&
		(status == http.StatusOK || status == http.StatusPartialContent) {
		pkg.Key, pkg.Eligible = rankedPackage(obs.group.ID, obs.packagePath)
	}
	if client.Eligible || pkg.Eligible {
		o.store.RecordDownload(client, pkg, n)
	}
}

// ClientID is shared by request attribution and offline lookup. IPv4-mapped
// IPv6 addresses identify the same client as their IPv4 spelling.
func ClientID(key [32]byte, ip netip.Addr) string {
	if !ip.IsValid() || ip.Zone() != "" {
		return ""
	}
	ip = ip.Unmap()
	family := byte(6)
	if ip.Is4() {
		family = 4
	}
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte("apt-proxy/client/v1\x00"))
	_, _ = mac.Write([]byte{family})
	_, _ = mac.Write(ip.AsSlice())
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func clientAddress(r *http.Request, trusted []netip.Prefix) netip.Addr {
	peer, err := netip.ParseAddr(r.RemoteAddr)
	if err != nil {
		addrPort, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil {
			return netip.Addr{}
		}
		peer = addrPort.Addr()
	}
	if peer.Zone() != "" {
		return netip.Addr{}
	}
	peer = peer.Unmap()
	isTrusted := func(ip netip.Addr) bool {
		for _, network := range trusted {
			if network.Contains(ip) {
				return true
			}
		}
		return false
	}
	if !isTrusted(peer) {
		return peer
	}

	// Follow header field lines in wire order, starting at the proxy that
	// actually opened this connection. Select the first untrusted hop, but
	// reject the entire chain if any entry is malformed.
	const maxHops = 32
	const maxBytes = 4096
	var hops, fieldBytes int
	var client netip.Addr
	fields := r.Header.Values("X-Forwarded-For")
	for i := len(fields) - 1; i >= 0; i-- {
		field := fields[i]
		if len(field) > maxBytes-fieldBytes {
			return netip.Addr{}
		}
		fieldBytes += len(field)
		for {
			hops++
			if hops > maxHops {
				return netip.Addr{}
			}
			cut := strings.LastIndexByte(field, ',')
			ip, err := netip.ParseAddr(strings.Trim(field[cut+1:], " \t"))
			if err != nil || ip.Zone() != "" {
				return netip.Addr{}
			}
			ip = ip.Unmap()
			if !client.IsValid() && !isTrusted(ip) {
				client = ip
			}
			if cut < 0 {
				break
			}
			field = field[:cut]
		}
	}
	return client
}
