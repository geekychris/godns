<p align="center">
  <img src="assets/logo.png" alt="Godns logo" width="180">
</p>

# GoDNS

## Project Overview

GoDNS is a flexible, plugin-based DNS server written in Go. It provides DNS resolution services with the ability to:

1. Forward and cache DNS queries to upstream DNS servers
2. Resolve hostnames through customizable plugins
3. Support multiple resolution strategies including round-robin load balancing
4. Provide a REST API for dynamic DNS management

The server is designed to be highly extensible, allowing developers to implement custom resolution strategies for specific hostname patterns, while falling back to traditional DNS resolution for others.

## Features

- **DNS Forwarding**: Forward DNS queries to configurable upstream DNS servers
- **Caching**: Cache DNS responses to reduce latency and external queries
- **Plugin System**: Extensible plugin architecture for custom hostname resolution
- **Pattern Matching**: Route DNS queries to specific plugins based on hostname patterns
- **Multiple Resolution Strategies**: Support for round-robin and other load balancing techniques
- **REST API**: HTTP interface for runtime configuration and DNS entry management
- **Metrics and Monitoring**: Performance and health metrics for observability
- **Configurable Logging**: Detailed logging with adjustable verbosity

## Architecture

GoDNS is structured as a modular application with the following components:

```
godns/
├── cmd/
│   ├── godns/          # Server executable entry point
│   ├── godns-client/   # Test client
│   └── godns-keygen/   # DNSSEC key generator
├── internal/
│   ├── config/         # Configuration handling
│   ├── metrics/        # Prometheus metrics
│   ├── rest/           # REST API (bearer-token auth for writes)
│   └── server/         # DNS server: cache, plugin dispatch, upstream forwarding
├── pkg/
│   └── api/            # Public API for plugin development (Resolver, RecordProvider)
└── plugins/
    ├── cloudstack/     # cloud-stack service registry served as A/AAAA/SRV/TXT
    ├── dnssec/         # DNSSEC signing and validation
    ├── file/           # File-based DNS resolution
    └── memory/         # In-memory DNS resolution with REST management
```

Everything lives in `internal/server`: there are no separate cache, forward,
plugin or resolver packages. The resolution process is:

1. The server receives a DNS query.
2. If a record provider (such as the `cloudstack` plugin) owns the name's zone,
   it answers every record type for that name itself. These answers are never
   cached by the server and never forwarded upstream, so health changes show up
   immediately.
3. Otherwise, for `A` queries, the in-memory cache is checked first, then the
   registered resolver plugins in order of registration.
4. If no plugin resolves the name, the query is forwarded to the upstream DNS servers.
5. Successful `A` results are cached for `server.cache_ttl`. All other record
   types are forwarded to upstream as-is.

## Plugin System

GoDNS supports a flexible plugin system that allows for custom hostname resolution. Plugins implement the following interface:

```go
type Resolver interface {
    // CanResolve determines if this plugin can resolve the given hostname
    CanResolve(hostname string) bool
    
    // Resolve returns IP addresses for the given hostname
    Resolve(hostname string) ([]net.IP, error)
    
    // Name returns the plugin's name
    Name() string
}
```

Plugins are registered with the server at startup and are consulted in order of registration when resolving hostnames.

### Built-in Plugins

GoDNS comes with these plugins:

1. **File Plugin**: Resolves hostnames based on entries in a hosts-style file
2. **Memory Plugin**: Maintains an in-memory registry of hostnames and IP addresses, configurable via a REST API
3. **CloudStack Plugin**: Serves cloud-stack's service registry as DNS (A/AAAA/SRV/TXT); see [below](#cloud-stack-service-registry-plugin)

Zone-authoritative plugins such as CloudStack implement the optional
`api.RecordProvider` interface (`Handles(qname)` / `Lookup(qname, qtype)`)
rather than `Resolver`.
## Building and Running

### Prerequisites

- Go 1.18 or later
- Make (optional, for using the Makefile)

### Building from Source

```bash
# Clone the repository
git clone https://github.com/geekychris/godns.git
cd godns

# Install dependencies
make install

# Build the server and client
make build

# Alternatively, use Go commands directly
go build -o bin/godns cmd/godns/main.go
go build -o bin/godns-client cmd/godns-client/main.go
```

To install just the server: `go install github.com/geekychris/godns/cmd/godns@latest`.

### Running the Server

```bash
# Generate a default configuration file
make config

# Run with the generated configuration
make run

# Or run manually
./bin/godns -config config.yaml
```

### Running Tests

```bash
# Run all tests
make test

# Run tests with coverage report
make coverage

# Run linter
make lint

# Format code
make fmt
```

### Development Setup

1. Install dependencies:
   ```bash
   make install
   ```

2. Create a configuration file:
   ```bash
   make config
   ```

3. Modify the configuration file as needed:
   ```bash
   # Edit the configuration
   vim config.yaml
   ```

4. Build and run the server:
   ```bash
   make build
   ./bin/godns -config config.yaml
   ```

5. Run the client to test:
   ```bash
   # Query a hostname
   ./bin/godns-client query example.com
   
   # Add a DNS entry
   ./bin/godns-client add test.local 192.168.1.10 192.168.1.11
   ```

### Docker Support

```bash
# Build the Docker image
docker build -t godns .

# Run the container
docker run -p 53:53/udp -p 8080:8080 -v $(pwd)/config.yaml:/app/config.yaml godns
```
```

## Configuration

GoDNS is configured using a YAML file. By default, it looks for `config.yaml` in the current directory, but you can specify a different file using the `-config` flag.

Example configuration:

```yaml
server:
  # DNS server settings
  address: "0.0.0.0"
  port: 53
  # Time-to-live for cached entries in seconds
  cache_ttl: 3600

upstream:
  # Upstream DNS servers
  servers:
    - "8.8.8.8:53"
    - "1.1.1.1:53"
  # Timeout for upstream queries in seconds
  timeout: 5

plugins:
  # Plugin configurations
  file:
    enabled: true
    path: "/etc/godns/hosts"
    refresh_interval: 60  # Seconds
  
  memory:
    enabled: true
    # Default entries to load
    entries:
      - hostname: "example.local"
        ips: ["192.168.1.10", "192.168.1.11"]
    
rest:
  # REST API settings
  enabled: true
  address: "0.0.0.0"
  port: 8080
  # Bearer token required for writes (PUT/DELETE). Without it writes are
  # refused with 403. Prefer the GODNS_REST_TOKEN environment variable.
  auth_token: ""

logging:
  level: "info"  # debug, info, warn, error
  format: "text" # text or json
```

### REST API authentication

`GET` endpoints (`/api/entries`, `/api/resolve/...`, `/api/health`, `/metrics`)
are open. Anything that changes data (`PUT`, `DELETE`) requires
`Authorization: Bearer <token>`, where the token is `rest.auth_token` or the
`GODNS_REST_TOKEN` environment variable (the variable wins). Requests with a
missing or wrong token get `401`. **If no token is configured, writes are
refused with `403`** (fail closed), and a warning is logged at startup. This is
a behaviour change for existing deployments: set a token to keep using
`PUT`/`DELETE`.

```bash
export GODNS_REST_TOKEN=$(openssl rand -hex 24)   # also set on the server
curl -X PUT http://localhost:8080/api/entries \
  -H "Authorization: Bearer $GODNS_REST_TOKEN" -H "Content-Type: application/json" \
  -d '{"hostname": "service.local", "ips": ["10.0.0.1"]}'
```

`godns-client` sends the token from `-token` or `$GODNS_REST_TOKEN`. The token
travels in clear text over plain HTTP: keep the REST port on a trusted LAN or
behind TLS.

### Cloud-stack service registry plugin

The `cloudstack` plugin makes godns the DNS face of cloud-stack's service
registry, so any machine or pod can find a service by name without an HTTP
client. It follows cloud-stack's change feed (`GET /v1/registry/watch?revision=N`,
full resync on start or when a revision is missed) and keeps an in-memory copy.

```yaml
plugins:
  cloudstack:
    enabled: true
    url: "http://cloud-stack.lan:8080"
    token: ""                 # or GODNS_CLOUDSTACK_TOKEN
    zone: "lab.hitorro.com"   # required
    max_staleness: 5m         # serve last known data this long without the feed
    ttl: 5s                   # TTL of answers
    resync_interval: 0s       # optional periodic full resync (0 = off)
    request_timeout: 10s      # connect/handshake timeout
```

Service names live under `svc.<zone>`:

| Query | Answer |
|-------|--------|
| `A`/`AAAA` `<service>.svc.<zone>` | healthy instances of that family, weighted round-robin (weight 0 counts as 1, at most 8 records) |
| `SRV` `_<app>._tcp.<service>.svc.<zone>` | one record per healthy instance: port, weight, target `<instance>.<service>.svc.<zone>` (resolvable; also in the additional section) |
| `TXT` `<service>.svc.<zone>` | `url=<service url>`, `kind=<service kind>` |

```console
$ dig +short web.svc.lab.hitorro.com
$ dig +short SRV _http._tcp.web.svc.lab.hitorro.com
$ dig +short TXT web.svc.lab.hitorro.com
```

An unknown service is `NXDOMAIN`; a known service with no healthy instance (or
no record of the requested type) is `NOERROR` with an empty answer. Zone names
are answered locally and never forwarded or cached by godns. Unhealthy
instances disappear as soon as cloud-stack reports them (resolvers may keep them
for up to `ttl`).

**Staleness.** While the feed is connected data is current. If cloud-stack is
unreachable, godns keeps answering from the last known registry for
`max_staleness` (default 5m), then returns `SERVFAIL` for the zone until it
reconnects. On reconnect it performs a full resync, so changes made while
disconnected (additions, deletions, health flips) are applied.

The feed wire format is documented in
[plugins/cloudstack/README.md](plugins/cloudstack/README.md); see also
[examples/cloudstack-config.yaml](examples/cloudstack-config.yaml).

#### Deployment and forwarding the zone

Run godns on the LAN, for example on `spark` and on `mp-cluster` (two
instances give redundancy; each follows the feed independently). Use UDP port
53 directly (needs `CAP_NET_BIND_SERVICE` or root), or a high port plus a
redirect. godns listens on UDP only. godns is authoritative for the zone and
does not do health checks itself.

Then forward only the zone to it, leaving everything else with your normal resolver.

*CoreDNS* (Corefile):

```
lab.hitorro.com:53 {
    forward . 192.168.1.10 192.168.1.11
    cache 5
}
```

*dnsmasq / OpenWrt / Pi-hole* (conditional forwarding, one `server=` per godns instance):

```
server=/lab.hitorro.com/192.168.1.10
server=/lab.hitorro.com/192.168.1.11
```

On OpenWrt this is the "DNS forwardings" field as `/lab.hitorro.com/192.168.1.10`
(or `uci add_list dhcp.@dnsmasq[0].server='/lab.hitorro.com/192.168.1.10'`).

*Consumer routers*: look for "conditional forwarding", "domain-based DNS" or
"DNS rules": set domain `lab.hitorro.com`, server = a godns address.

*Kubernetes CoreDNS*: add the `lab.hitorro.com:53 { forward . ... }` block above
to the `coredns` ConfigMap so pods can resolve services.

Check it with `dig @192.168.1.10 web.svc.lab.hitorro.com`.

### DNSSEC (optional)

GoDNS can sign authoritative answers and validate DNSSEC signatures on
upstream responses. Both are opt-in via a `dnssec:` config section and off
by default; see [docs/dnssec.md](docs/dnssec.md) and
[examples/dnssec-config.yaml](examples/dnssec-config.yaml) for key
generation, config wiring, and rotation.

## Extending the System

### Creating a New Plugin

To create a new plugin, implement the `Resolver` interface from the `pkg/api` package:

1. Create a new directory under `plugins/` for your plugin
2. Implement the `Resolver` interface
3. Add a registration function in your plugin
4. Import and register your plugin in `cmd/godns/main.go`

Here's a simple example:

```go
package myplugin

import (
	"net"
	
	"github.com/geekychris/godns/pkg/api"
)

type MyPlugin struct {
	// Your plugin configuration and state
}

func (p *MyPlugin) CanResolve(hostname string) bool {
	// Implement logic to determine if your plugin can resolve this hostname
	return strings.HasSuffix(hostname, ".example")
}

func (p *MyPlugin) Resolve(hostname string) ([]net.IP, error) {
	// Implement resolution logic
	return []net.IP{net.ParseIP("192.168.1.1")}, nil
}

func (p *MyPlugin) Name() string {
	return "myplugin"
}

// NewMyPlugin creates a new instance of MyPlugin
func NewMyPlugin(config map[string]interface{}) (api.Resolver, error) {
	// Parse configuration and initialize your plugin
	return &MyPlugin{}, nil
}
```

### Using the REST API for Runtime Management

The REST API allows for runtime configuration and management:

```bash
# Add or update a DNS entry
curl -X PUT http://localhost:8080/api/entries \
  -H "Authorization: Bearer $GODNS_REST_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "hostname": "service.local",
    "ips": ["10.0.0.1", "10.0.0.2"]
  }'

# Query an entry
curl http://localhost:8080/api/entries/service.local

# Delete an entry
curl -X DELETE http://localhost:8080/api/entries/service.local \
  -H "Authorization: Bearer $GODNS_REST_TOKEN"
```
## Examples

### Basic Usage

```bash
# Start the server with default configuration
./bin/godns

# Query a hostname using the test client
./bin/godns-client query example.com

# Query a hostname using dig
dig @localhost example.com
```

### Using the File Plugin

Create a hosts file at `/etc/godns/hosts`:
```
192.168.1.10 service1.local
192.168.1.11 service1.local
192.168.1.20 service2.local
```

Update your configuration to enable the file plugin:
```yaml
plugins:
  file:
    enabled: true
    path: "/etc/godns/hosts"
    refresh_interval: 60
```

### Using the Memory Plugin with REST API

Start the server with the memory plugin enabled:
```yaml
plugins:
  memory:
    enabled: true
```

#### Using the Client Tool with the Memory Plugin

```bash
# Add a new DNS entry
./bin/godns-client add api.local 10.0.0.1 10.0.0.2 10.0.0.3

# List all DNS entries
./bin/godns-client list

# Get a specific DNS entry
./bin/godns-client get api.local

# Delete a DNS entry
./bin/godns-client delete api.local

# Query a hostname
./bin/godns-client query api.local
```

#### Using curl with the REST API

Add entries using the REST API:
```bash
curl -X PUT http://localhost:8080/api/entries \
  -H "Authorization: Bearer $GODNS_REST_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "hostname": "api.local",
    "ips": ["10.0.0.1", "10.0.0.2", "10.0.0.3"]
  }'

# List all entries
curl http://localhost:8080/api/entries

# Get a specific entry
curl http://localhost:8080/api/entries/api.local

# Delete an entry
curl -X DELETE http://localhost:8080/api/entries/api.local \
  -H "Authorization: Bearer $GODNS_REST_TOKEN"
```

Query the hostname:
```bash
dig @localhost api.local
```

The server will rotate through the IP addresses in a round-robin fashion.

### Client Tool Options

The client tool supports various options:

```bash
./bin/godns-client --help

# Options:
#   -dns-server string
#        DNS server address (default "localhost")
#   -dns-port int
#        DNS server port (default 53)
#   -rest-server string
#        REST API server address (default "localhost")
#   -rest-port int
#        REST API server port (default 8080)
#   -token string
#        Bearer token for REST writes (default $GODNS_REST_TOKEN)
#   -timeout duration
#        Timeout for operations (default 5s)
```

Example with custom options:
```bash
./bin/godns-client -dns-server 192.168.1.10 -dns-port 5353 query example.com
```
The server will rotate through the IP addresses in a round-robin fashion.

---

## License

This project is licensed under the MIT License - see the LICENSE file for details.

