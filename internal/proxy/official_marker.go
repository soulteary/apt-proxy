package proxy

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/soulteary/apt-proxy/internal/access"
	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/sharedcache"
)

const debianCDN = "cdn-fastly.deb.debian.org"

func officialCacheScope(follow bool, policy *access.UpstreamConfig) string {
	var hosts, networks []string
	var ports []int
	guarded := policy != nil && policy.Enabled
	if guarded {
		hosts, networks, ports = slices.Clone(policy.AllowedHosts), slices.Clone(policy.AllowCIDRs), slices.Clone(policy.AllowedPorts)
		slices.Sort(hosts)
		slices.Sort(networks)
		slices.Sort(ports)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%t %t %q %v %q", follow, guarded, hosts, ports, networks))))
}

func (ap *PackageStruct) officialDebianEnabled(mode distro.ModeSet) bool {
	if ap.officialScope == "" || ap.registry == nil || !mode.Has(distro.TypeDebian) {
		return false
	}
	d, ok := ap.registry.GetByID(distro.DistroDebian)
	return ok && d.Type == distro.TypeDebian
}

// The explicit passthrough parser accepts historical spellings. Implicit
// authorization only applies to these two request-target forms.
func officialMarkerTarget(r *http.Request) (authority, path string, ok bool) {
	raw := r.URL.EscapedPath()
	host := r.URL.Host
	if host == "" {
		host = r.Host
	}
	switch {
	case strings.EqualFold(host, "HTTPS") && (r.URL.Scheme == "" || r.URL.Scheme == "http") && strings.HasPrefix(raw, "///"):
		raw = raw[3:]
	case r.URL.Host == "" && len(raw) >= len("/HTTPS///") && strings.EqualFold(raw[:len("/HTTPS///")], "/HTTPS///"):
		raw = raw[len("/HTTPS///"):]
	default:
		return "", "", false
	}
	authority, tail, _ := strings.Cut(raw, "/")
	return authority, "/" + tail, true
}

func officialHost(authority string) string {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSuffix(authority, ":443")), ".")
	switch host {
	case "deb.debian.org", "security.debian.org", debianCDN:
		return host
	}
	return ""
}

// Validate each escaped segment before using it for either routing or I/O.
// A decoded percent can introduce a second interpretation at another hop.
func officialArchivePath(raw string) (root, escaped string, ok bool) {
	if !strings.HasPrefix(raw, "/") {
		return "", "", false
	}
	name, _, slash := strings.Cut(raw[1:], "/")
	if name != "debian" && name != "debian-security" {
		return "", "", false
	}
	if !slash {
		raw += "/"
	}
	for segment := range strings.SplitSeq(strings.TrimSuffix(raw[1:], "/"), "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/%\\") ||
			strings.IndexFunc(decoded, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return "", "", false
		}
	}
	return name, raw, true
}

func (ap *PackageStruct) acceptOfficialMarker(r *http.Request) (int, string) {
	authority, raw, ok := officialMarkerTarget(r)
	host := officialHost(authority)
	if !ok || host == "" || host == debianCDN {
		return 0, ""
	}
	root, escaped, valid := officialArchivePath(raw)
	if !valid || (host == "security.debian.org" && root != "debian-security") {
		return http.StatusForbidden, "path outside the official Debian archive"
	}
	if privateRepositoryRequest(r) {
		return http.StatusForbidden, "authenticated repository requests require explicit passthrough"
	}
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 || len(r.Trailer) != 0 {
		return http.StatusBadRequest, "official archive requests cannot carry a body or trailers"
	}
	r.Header = officialRequestHeaders(r.Header)
	path, _ := url.PathUnescape(escaped) // validated segment by segment above
	r.URL.Scheme, r.URL.Host, r.Host = "https", host, host
	r.URL.Path, r.URL.RawPath = path, escaped
	*r = *sharedcache.WithOfficialMarkerScope(r, ap.officialScope)
	ap.log.Debug().Str("origin", host).Str("archive", root).Msg("serving official Debian HTTPS marker")
	return http.StatusOK, ""
}

func officialRequestHeaders(source http.Header) http.Header {
	h := make(http.Header)
	for key, values := range source {
		switch http.CanonicalHeaderKey(key) {
		case "Accept", "Accept-Encoding", "Accept-Language", "User-Agent", "Cache-Control", "Pragma", "Range", "If-Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since":
			h[http.CanonicalHeaderKey(key)] = slices.Clone(values)
		}
	}
	for _, value := range source.Values("Connection") {
		for field := range strings.SplitSeq(value, ",") {
			h.Del(strings.TrimSpace(field))
		}
	}
	return h
}
