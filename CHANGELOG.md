# Changelog

## Unreleased

### Fixed

- DIMM metrics (`ilo_memory_dimm_healthy`, `ilo_memory_dimm_byte`) were missing on iLO 4. iLO 4 links the memory
  collection only in `Oem.Hp.Links.Memory`, not in the standard `Memory` property.
- Redirects of the iLO are no longer followed. A redirect could forward the credentials (session login body,
  `X-Auth-Token`, or basic auth to another port of the same host) to a host not allowed by `-web.allowed-targets`.
- `ilo_storage_disk_capacity_byte` was 1024 times too small for drives reported via the HPE SmartStorage API (iLO 4/5).
- Processors without socket (e.g. GPUs listed as processors by iLO 6) had identical labels, so only one of them
  was reported. The `socket` label now falls back to the processor ID.
- On iLO 6 and 7, the HPE SmartStorage API (removed in iLO 6) was requested on every scrape. The failing request
  caused an error log per scrape and suppressed `ilo_system_scrape_duration_second`.
- SmartStorage drives were not collected on iLO 5 firmware returning controller links without trailing slash.
- Drives of iLO 5 Smart Array controllers reported by both the DMTF storage model and the SmartStorage API are
  only reported once (from the DMTF storage model).
- Empty DIMM slots, empty drive bays, absent fans and empty CPU sockets are no longer reported (empty DIMM slots
  were reported with `ilo_memory_dimm_byte` 0 and `ilo_memory_dimm_healthy` 1). `ilo_processor_count` does not
  count empty sockets.
- `ilo_power_up` (0) and `ilo_system_info` (with empty labels) were reported when the system resource could not be
  retrieved, e.g. for unreachable hosts. They are now omitted, `ilo_up` is 0 instead.
- `ilo_memory_healthy` and `ilo_memory_total_byte` were described but never reported. They are now reported based
  on the memory summary of the system resource.
- Temperature sensors and fans with the same name had identical labels, so all but one of them were silently
  dropped. Some firmware (e.g. iLO 5 v2.72) reports several sensors named e.g. `23-HD Controller-I/O controller`.
  Names occurring more than once are now suffixed with the ID of the sensor (e.g.
  `23-HD Controller-I/O controller #41`), names occurring once are unchanged.
- Requests for resources iLO has to retrieve from devices first (e.g. storage of NVMe drives managed by iLO 5)
  are answered with `400 Bad Request` (`iLO.2.x.ResourceNotReadyRetry`) until the data is available. These requests
  are retried after the delay given by the iLO (max. 10s, up to 3 times and only if the scrape deadline allows),
  instead of failing the storage collector. Since iLO 5 keeps this data fresh for a few seconds only, such resources
  are rarely ready as a whole when requested with `$expand`: they are retrieved without `$expand` instead (members
  requested individually). Such responses no longer disable `$expand` for the iLO.
- `SIGINT` (Ctrl-C) did not stop the exporter, `SIGTERM` did not shut it down gracefully and pending traces were not flushed.
- `API_USERNAME`/`API_PASSWORD` overwrote both credentials when only one of `-api.username`/`-api.password` was set.
- The version reported by release binaries and container images is now set at build time.

### Added

- New metrics:
  - `ilo_up`: 1 if the system resource of the iLO could be retrieved, 0 otherwise.
  - `ilo_scrape_collector_success{collector}` and `ilo_scrape_collector_duration_seconds{collector}` per collector
    (`system`, `manager`, `power`, `thermal`, `processor`, `storage`, `memory`).
  - `ilo_scrape_redfish_requests`: number of Redfish requests sent during the scrape, to monitor the load on the iLO.
- The `collect[]` query parameter limits a scrape to the given collectors, e.g.
  `/metrics?host=ilo1&collect[]=power&collect[]=thermal`. This allows scraping inventory (`memory`, `processor`,
  `storage`) less often than health and sensor data. The system resource is always collected.
- When the iLO is unreachable or rejects the credentials, no further requests are sent after the system resource.
  Previously every collector tried, causing several failed logins per scrape.
- `ilo_exporter_build_info{version,goversion}` reports the version of the exporter with every scrape, so the
  deployed versions can be queried, e.g. `count by (version) (ilo_exporter_build_info)`.
- `-log.level` (`debug`, `info`, `warn`, `error`; default `info`) and `-log.format` (`logfmt`, `json`).
- `-log.redfish-bodies` logs every Redfish response body at debug level.
- `-api.timeout` limits the duration of a scrape. Scrapes are also limited by the scrape timeout sent by Prometheus
  (`X-Prometheus-Scrape-Timeout-Seconds`) minus `-web.timeout-offset` (default `500ms`) and by `-web.write-timeout`.
  When the limit is reached, pending Redfish requests are canceled and the metrics collected so far are returned.
  Previously, requests continued after Prometheus had given up on the scrape.
- `-api.insecure-skip-verify` (default `true`, as before) and `-api.ca-file` to verify iLO certificates.
- `-api.idle-conn-timeout` (default `1m`) closes idle connections to an iLO.
- `-api.discovery-ttl` (default `1h`) and `-api.cache-max-hosts` (default `4096`): the capabilities and resource
  layout of an iLO are discovered once and cached (4 requests per iLO and hour). The cache is invalidated when a
  resource is not found, the firmware version changes or the IP address points to another system.
- **Collections (memory, processors, drives) are retrieved with a single request using `$expand=.`** if supported
  by the iLO (iLO 5, 6 and 7). This reduces the number of requests per scrape from about 45 to about 10 for a
  typical server. `-api.expand=false` disables it. Paginated collections (`Members@odata.nextLink`) are supported.
- Support for iLOs without the deprecated `Power` and `Thermal` resources of the chassis: fans, temperatures, power
  supplies and power (capacity and current consumption) are collected from `ThermalSubsystem`, `Sensors`,
  `PowerSubsystem` and `EnvironmentMetrics` instead, using the same metric names and labels. Average, minimum and
  maximum power consumption are not available from these resources. As long as an iLO provides the deprecated
  resources (iLO 5, 6 and 7 up to at least v1.25), they are used since they contain all metrics in two requests.
- `-api.auth=session` authenticates using one Redfish session per iLO instead of HTTP basic authentication
  (default `basic`). With basic authentication iLO creates and deletes a session for every request, which is
  expensive especially for directory (LDAP/AD) accounts. Sessions are created on first use, renewed when expired
  and deleted on shutdown or when the host is evicted from the cache (`-api.cache-max-hosts`). Session
  authentication is required for iLOs with basic authentication disabled.
- Example alert rule `iLO Up` based on `ilo_up`. The `Power Up` alert no longer fires for unreachable iLOs.
- Tracing using OTLP over HTTP (`-tracing.collector.protocol=http/protobuf`) and TLS: `-tracing.collector.endpoint`
  takes a URL (`https://` for TLS) or `host:port`. Headers (e.g. for authentication), certificates, compression and
  timeout are read from the standard `OTEL_EXPORTER_OTLP_*` environment variables, the service name and resource
  attributes from `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES` and the sampler from `OTEL_TRACES_SAMPLER`.
- Spans for the scrape request (continuing a trace context sent by the client), the topology discovery and every
  HTTP request sent to the iLO (including retries and session logins), with events for connection handling, resources
  not ready, `$expand` fallbacks and session renewals. The scrape span reports the outcome (`ilo.up`,
  `ilo.failed_collectors`, `ilo.redfish.requests`, `ilo.firmware_version`) and fails if the scrape is incomplete.

### Changed

- **The `location` label of NVMe drives attached to the system** (storage subsystems managed by iLO, e.g.
  `DA000000`) is the physical location (e.g. `Embedded:Port=5A:Box=1:Bay=3`) instead of the deprecated location
  (e.g. `1:3`), which did not contain the port. This starts new series for these drives.
- Logging is quiet by default: Redfish requests are only logged at debug level and response bodies only with
  `-log.redfish-bodies` (previously every request and response body was logged at info level).
  Instead of one error per failed request, a warning is logged when an iLO goes down, a scrape becomes
  incomplete or metrics are dropped because of invalid series (e.g. duplicates), and an info message when it
  recovers. Dropped metrics were not logged at all before.
- Resources are located by following the links of the Redfish service instead of using hard coded paths
  (`Systems/1`, `Chassis/1`, `Managers/1` remain the fallback).
- **Connections to an iLO are reused across scrapes** (HTTP keep-alive), avoiding a TLS handshake per request
  and per scrape. Connections are no longer leaked after a scrape.
- **`-api.max-concurrent-requests` now limits the requests per iLO across all concurrent scrapes**, e.g. when
  scraped by multiple Prometheus servers. Previously the limit applied per scrape. `0` means unlimited
  (previously `0` blocked all requests).
- HTTP proxy environment variables are still ignored and HTTP/1.1 is still used for Redfish requests.
- Errors of Redfish requests include the Redfish message ID of the error response (e.g.
  `returned 400 Bad Request (Base.1.4.ResourceMissingAtURI)`), which explains why the iLO rejected the request.
- Logging uses `log/slog` (Prometheus `promslog` format) instead of logrus.
- The binary in release archives is named `ilo_exporter` (was `ilo5_exporter`), matching the container image.
- Tracing: the span attributes `host` and `URI` are named `ilo.host` and `url.full`. The sampler follows the sampling
  decision of an incoming trace context (`parentbased_always_on`, was `always_on`). Errors of the OpenTelemetry SDK
  (e.g. failed exports) are logged using the configured log format. `-tracing.collector.grpc-endpoint` is deprecated
  in favor of `-tracing.collector.endpoint`.

## 1.1.3

### Fixed

- The Go version was raised to 1.26.10 for builds and releases and to 1.27.3 for the container image, fixing
  GO-2026-6809 (`crypto/x509` did not distrust compromised intermediate certificates).

### Changed

- Updated dependencies.

## 1.1.2

### Fixed

- The exporter could crash when a Redfish collection contained links to unexpected paths.
  Since the `host` parameter was not validated, this could be triggered by anyone able to reach the exporter.
- The `host` parameter is now validated to be `host[:port]`. Previously a crafted parameter could send the
  configured credentials to an arbitrary host or path. Requests without or with an invalid `host` are answered
  with `400 Bad Request` (was `500`) and are no longer logged as errors.

### Added

- `-web.allowed-targets` restricts the hosts which can be scraped to a list of host names, domain suffixes
  (`.example.com` or `*.example.com`), IP addresses and CIDR prefixes. Hosts which are not allowed are answered
  with `403 Forbidden`. Without it all hosts can be scraped as before (the configured credentials are sent to every
  requested host); a warning is logged at startup.
