# Shared download and temporary-storage limits

The daemon uses one per-process resource manager for unknown-length download
spools, HTTP cache response copies, native disk body/header staging, and S3
inline/spilled copies. Known-length responses also require an active download
slot and obey the object limit; a Content-Length declaration does not bypass
admission.

```yaml
resources:
  max_object_mb: 1024
  total_temp_mb: 4096
  max_active_downloads: 32
  min_free_mb: 128
  disk_probe_batch_kib: 0
  prioritize_final_disk_probe: false
```

All units are MiB. Omitted or zero values select these bounded defaults.
Negative values and unit overflow are rejected. If `resources.total_temp_mb` is
omitted, an explicit legacy `download.total_spool_mb` supplies the shared total.
The legacy unknown-length spool budget remains an additional sub-limit;
`download.max_spool_mb` still bounds that preliminary response copy.
`download.timeout_seconds` bounds upstream transfer time and S3 PUT time
(default 20 minutes).

Admission is nonblocking: a copy cannot wait for capacity occupied by another
copy of the same response. Retained bytes count until the anonymous descriptor
closes, a native stage publishes, or a named temporary file is successfully
removed. Failed removal retains its charge. S3 switches from exact-size inline
chunks to an anonymous disk file; both copies are charged during that switch,
then the inline charge is released. An expired, failed or canceled transfer
releases its active slot and closes owned response bodies. HTTP cache writes
keep the response-copy charge until background publication finishes.

By default, every disk reservation checks the destination filesystem's available space.
It conservatively subtracts all held temporary reservations as well as the
configured headroom, preventing concurrent writers from each promising the
same free space. This can refuse admission before the physical filesystem is
full. Inspection failures refuse admission; Linux and macOS provide this
check. Temporary space retained by unrelated programs or processes is visible
through filesystem free space, but the byte and download counters are local to
one daemon. Operators sharing a volume should allocate per-instance limits.

Set `resources.disk_probe_batch_kib` to a value from 1 to 4096 to reuse
a filesystem measurement. A value of 1024 allows the process to grant up to
1 MiB from one measurement, for at most 100 ms. Omit the setting or set it
to zero to check every write. The byte cap and active-download limit still
apply to each operation. External writers can consume space between checks.
Each daemon on a shared volume has its own allowance and outstanding writes.

With strict disk checks (`disk_probe_batch_kib: 0`), enabling
`resources.prioritize_final_disk_probe` lets the last staging write of an
eligible fixed-length HTTP/1.1 download take a turn in the disk-check queue.
This applies to multi-write responses using `cache.direct_stage` and
`cache.defer_fixed_stage_close`. When both ordinary and final writes are
waiting, they alternate on a single probe slot, in arrival order within each
queue. Each grant still checks its destination and charges the existing lease
before writing. The option is off by default and has no effect on batched probes.

A new disk lease checks its destination on its first write. Native cache entry
staging uses `staging/v1` under the cache root, which may be a separate mount.
S3 spills use its local temporary directory. Closing a disk lease or returning bytes after a short write discards the unused allowance. A rename
can leave all published bytes on disk. Only a fresh measurement can grant
space again. Near the configured headroom, or for a write larger than the batch,
the process checks the individual write. A failed check refuses admission.

Writers check each reservation while a repository download awaits its first
mirror bytes. Once a cold response has been admitted for caching, this also
applies until its first body bytes are flushed to the client or the request
ends. Other downloads can continue making progress during either interval.
Unknown-length and by-hash verification can use batching during their own
initial spool, before the response is ready for delivery.

When batching is available, a single download can reuse the remaining allowance
for successive writes to its response spool. While downloads overlap, each
spool write needs a measurement that started after the write requested space.
Writers already waiting on the same destination can share that measurement
up to the batch limit. Cache publication can use its remaining allowance
across successive writes.

An active-download or shared temporary-resource admission refusal produces 503
and `Retry-After: 1`. The additional legacy unknown-length spool size/budget
sub-limit still produces 502. An upstream object exceeding the limit is rejected before
headers when its length is known; an unknown-length object must complete its
bounded spool first. A falsely declared stream is capped as it is read.
A later cache-copy refusal preserves the complete response already delivered
from upstream and skips publication. Cache hits need no upstream slot.

With `cache.direct_stage: true`, a file reused for download verification,
response delivery and publication carries one disk reservation. The check
uses the file's staging directory. Ordinary unknown-length downloads also
retain their legacy spool sub-limit until the delivery reader closes. Cache
headers and any overlapping fallback copies have separate reservations.
Fixed-length capture may use up to 128 KiB of charged scratch memory per
response and releases it before writing the tail. The proxy can reuse up to
32 network read buffers of 128 KiB each per server. Network buffers are
outside the temporary-file budget. Disk probe batching remains independent.

With `cache.defer_unknown_sha256: true`, an eligible ordinary unknown-length
response reserves 128 bytes of temporary memory for the unfinished BLAKE3
and file SHA-256 blocks (64 bytes each). If that reservation is refused before
the first mirror read, the download uses synchronous SHA-256. File verification
during delivery reuses the reservation. A verification worker borrows a network
buffer from the same 32-slot pool for read-ahead. When the pool or worker slots
are exhausted, the cache reads and verifies the file in the delivery caller's
buffer. Shared by-hash downloads retain their existing limit.

S3 cache writes use streaming single PUT rather than SDK multipart buffering,
so uncharged large part buffers do not accumulate outside this budget.
`resources.max_object_mb` must be at most 5120 on S3, and the writer independently
rejects bytes beyond that single-PUT cap. Disk storage may use a larger explicit
object cap. Upload deadlines, errors and spill failures release retained
inline/disk charges.

`cache.max_size_gb` governs admitted persistent entries separately. Temporary
limits do not count persistent cache objects, HTTP/network framing buffers,
small bookkeeping structures or invalidation-marker journals. They cover
payload copies, including S3 inline payload memory; they are not a total Go
heap or process RSS limit. Ordinary process exit and SIGKILL reclaim anonymous
spools and S3 spills. Shared-disk native publication may require offline orphan
cleanup as described by the cache coordination configuration.
