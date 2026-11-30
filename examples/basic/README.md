# basic

The smallest viable apt-proxy deployment: one container, default settings,
local in-container cache. Useful for trying apt-proxy out on a single host.

## Run

```bash
cd examples/basic
docker compose up -d
```

## Verify

```bash
curl -I http://127.0.0.1:3142/healthz

curl -x http://127.0.0.1:3142 \
     http://archive.ubuntu.com/ubuntu/dists/noble/Release
```

## Use it from clients

Point apt at the proxy on the host (Linux client example):

```bash
echo 'Acquire::http::Proxy "http://<host-ip>:3142";' \
  | sudo tee /etc/apt/apt.conf.d/00proxy
sudo apt-get update
```

### Debian HTTPS mirror lists

With Debian enabled, v0.20.2 accepts the following entries in the client's
existing `mirror+file` lists. Use one URL per line in the indicated file.

| Mirror list | Entry |
| --- | --- |
| `/etc/apt/mirrors/debian.list` | `http://HTTPS///deb.debian.org/debian` |
| `/etc/apt/mirrors/debian-security.list` | `http://HTTPS///deb.debian.org/debian-security` |

To check both routes from the proxy host with the Bookworm suites:

```sh
curl -fsSI --noproxy '' -x http://127.0.0.1:3142 http://HTTPS///deb.debian.org/debian/dists/bookworm/InRelease
curl -fsSI --noproxy '' -x http://127.0.0.1:3142 http://HTTPS///deb.debian.org/debian-security/dists/bookworm-security/InRelease
```

Both requests should return HTTP 200. Run `sudo apt-get update` on the client
to verify the signed metadata for its configured suites. See the
[official marker routing rules](../../docs/repository-configuration.md#official-debian-https-markers).

## Notes

- Cache lives **inside the container** in this example. It survives a stop/start
  of the same container but is lost when the container is removed or recreated.
  To retain it across recreation, mount a writable volume at
  `/var/cache/apt-proxy` or switch to the
  [`../s3-otterio/`](../s3-otterio/) example.
- Need to pin upstream mirrors? See [`../specify-mirrors/`](../specify-mirrors/).
