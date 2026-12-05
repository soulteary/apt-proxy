// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/soulteary/apt-proxy/internal/api"
	"github.com/soulteary/apt-proxy/internal/config"
	apperrors "github.com/soulteary/apt-proxy/internal/errors"
	"github.com/soulteary/apt-proxy/internal/rankings"
	"github.com/soulteary/apt-proxy/internal/traffic"
)

func (s *Server) initRankings(trusted []netip.Prefix, policy config.RankingPolicy) *traffic.RankingObserver {
	cfg := s.config
	opts := cfg.Statistics.Rankings
	enabled := s.authMiddleware.IsEnabled() && cfg.Statistics.Mode != "off"
	packages, clients := enabled && opts.Packages, enabled && opts.Clients
	var dir string
	if base := cfg.StatisticsDir(); base != "" {
		dir = filepath.Join(base, "rankings")
	}
	var err error
	if cfg.Statistics.Mode == "memory" {
		s.rankings, err = rankings.OpenMemory(packages, clients, dir)
	} else {
		s.rankings, err = rankings.Open(packages, clients, dir, policy.Canonical, policy.Legacy)
	}
	if err != nil {
		s.log.Warn().Err(err).Msg("ranking history storage is unavailable")
	}
	if !s.authMiddleware.IsEnabled() && (opts.Packages || opts.Clients) {
		s.log.Warn().Msg("ranking collection requires management API authentication")
	}
	var key *[32]byte
	if clients {
		k := s.rankings.ClientKey()
		key = &k
	}
	return traffic.NewRankingObserver(s.rankings, packages, key, trusted)
}

func (s *Server) handleRankings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		api.WriteAppError(w, apperrors.New(apperrors.ErrMethodNotAllowed, "Method not allowed"))
		return
	}
	q, err := parseRankingQuery(r.URL.RawQuery)
	if err != nil {
		api.WriteAppError(w, apperrors.New(apperrors.ErrRequestInvalid, err.Error()))
		return
	}
	report := s.rankings.Report(q.kind, q.metric, q.window, q.limit)
	if report.Status == "busy" {
		w.Header().Set("Retry-After", "1")
		api.WriteAppError(w, apperrors.New(apperrors.ErrRateLimited, "another ranking report is being calculated"))
		return
	}
	result := struct {
		rankings.Report
		Persistence string `json:"persistence"`
	}{report, s.rankings.Persistence()}
	if err := api.WriteJSON(w, http.StatusOK, result); err != nil {
		s.log.Error().Err(err).Msg("failed to write ranking report")
	}
}

type rankingQuery struct {
	kind   rankings.Kind
	metric rankings.Metric
	window time.Duration
	limit  int
}

func parseRankingQuery(raw string) (rankingQuery, error) {
	result := rankingQuery{kind: rankings.Packages, metric: rankings.Requests, window: 24 * time.Hour, limit: rankings.DefaultLimit}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return result, errors.New("invalid query encoding")
	}
	for name, values := range q {
		if len(values) != 1 {
			return result, errors.New("each ranking parameter must appear once")
		}
		switch value := values[0]; name {
		case "kind":
			result.kind = rankings.Kind(value)
			if result.kind != rankings.Packages && result.kind != rankings.Clients {
				return result, errors.New("kind must be packages or clients")
			}
		case "sort":
			result.metric = rankings.Metric(value)
			if result.metric != rankings.Requests && result.metric != rankings.Bytes {
				return result, errors.New("sort must be requests or bytes")
			}
		case "window":
			switch value {
			case "24h":
			case "7d":
				result.window *= 7
			case "30d":
				result.window *= 30
			default:
				return result, errors.New("window must be 24h, 7d or 30d")
			}
		case "limit":
			result.limit, err = strconv.Atoi(value)
			if err != nil || result.limit < 1 || result.limit > rankings.MaxLimit {
				return result, fmt.Errorf("limit must be between 1 and %d", rankings.MaxLimit)
			}
		default:
			return result, errors.New("unknown ranking parameter")
		}
	}
	return result, nil
}

const rankingsUsage = "Usage: apt-proxy rankings <identify|clear-clients> --dir <rankings directory>"

// RunRankings operates only on the local ranking directory. identify reads a
// single address on stdin so it does not appear in argv or diagnostic messages.
func RunRankings(args []string, in io.Reader, out io.Writer) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, err := fmt.Fprintln(out, rankingsUsage)
		return err
	}
	if len(args) != 3 || args[1] != "--dir" || strings.TrimSpace(args[2]) == "" {
		return fmt.Errorf("invalid rankings command\n%s", rankingsUsage)
	}
	switch args[0] {
	case "clear-clients":
		return rankings.ClearClients(args[2])
	case "identify":
		const maxInput = 128
		raw, err := io.ReadAll(io.LimitReader(in, maxInput+1))
		if err != nil || len(raw) > maxInput {
			return errors.New("expected one IP address on stdin")
		}
		addr, err := netip.ParseAddr(strings.TrimSpace(string(raw)))
		if err != nil || addr.Zone() != "" {
			return errors.New("expected one IP address on stdin")
		}
		key, err := rankings.ReadClientKey(args[2])
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, traffic.ClientID(key, addr))
		return err
	default:
		return fmt.Errorf("invalid rankings command\n%s", rankingsUsage)
	}
}
