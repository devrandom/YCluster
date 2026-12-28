# YCluster Admin Interface

The YCluster admin interface provides comprehensive cluster management, monitoring, and operational tools through both web and command-line interfaces.

## Web Dashboard

Access the admin dashboard at `https://admin.your-domain.com/status` or `https://10.0.0.254/status`

### Dashboard Features

#### Real-time Monitoring
- **Auto-refresh**: Configurable intervals (5 seconds to 5 minutes)
- **Live updates**: Visual indicators for data refresh and errors
- **Responsive design**: Works on desktop and mobile devices

#### Node Status Overview
- **Node inventory**: All cluster nodes with type, IP, and status
- **Health monitoring**: Per-service health checks for each node
- **Leadership tracking**: Current storage and DHCP leaders
- **Drain management**: Ability to drain/undrain nodes for maintenance

#### Service Health Monitoring
The dashboard monitors these services across all nodes:
- **etcd**: Cluster coordination and configuration storage
- **Ceph**: Distributed storage health and status
- **PostgreSQL**: Database service (on storage leader only)
- **Qdrant**: Vector database service (on storage leader only)
- **Docker**: Container runtime and registry
- **DNS/DHCP**: Network services and leader election
- **TLS Certificates**: Expiry monitoring and renewal status
- **Clock Synchronization**: NTP sync and skew detection
- **VIP Status**: Virtual IP failover status
- **frp**: Reverse proxy for external access

#### Virtual IP (VIP) Management
- **Gateway VIP** (10.0.0.254): Cluster services and external access
- **Storage VIP** (10.0.0.100): Storage services like Docker registry
- **Uplink Service VIP**: Configurable external IP for incoming HTTP (follows storage leader)
- **Keepalived Status**: Service status across all nodes
- **Failover Monitoring**: Active node tracking and interface status

#### Certificate Management
- **Expiry Tracking**: Days until certificate expiration
- **Status Monitoring**: Valid, warning, critical, or expired states
- **Automatic Renewal**: Integration with Let's Encrypt
- **Subject Information**: Certificate details and issuer

#### Clock Synchronization
- **NTP Monitoring**: Clock offset detection across all nodes
- **Skew Alerts**: Warning and critical thresholds
- **Sync Status**: Per-node synchronization health

## API Endpoints

The admin service provides REST APIs for programmatic access:

### Node Management
- `GET /api/allocations` - List all node allocations
- `GET /api/status` - Get allocation counts by node type
- `POST /api/allocate?mac=<mac>` - Allocate hostname for MAC address

### WireGuard Remote-Node Bootstrap
The following endpoints are exposed on the public reverse proxy (`https://admin.<domain>/`) so remote boxes can join over the internet. Everything else under `/api` stays cluster-subnet only. See ARCHITECTURE.md for the transport design.
- `GET /bootstrap/wg` - Render the remote-node bootstrap script for Linux (curl | sudo bash)
- `GET /bootstrap/wg-macos` - Render the remote-node bootstrap script for macOS (curl | sudo bash)
- `POST /api/wg/register` - Allocate hostname+IP and register a wg pubkey as pending. Body: `{mac, type, pubkey}`. Returns `{hostname, ip, status, pubkey_sha256}`.
- `GET /api/wg/poll/<hostname>?fp=<pubkey_sha256>` - Capability-gated status poll. Returns `{status}` while pending, `{status: "approved", config}` once approved. The `fp` query param must match the fingerprint returned by `register`.

### Health Monitoring
- `GET /api/health` - Comprehensive health check for current node
- `GET /api/cluster-status` - Cluster-wide health status (JSON)
- `GET /api/ping` - Simple connectivity test
- `GET /api/time` - Current timestamp for sync checks

### Node Drain Management
- `POST /api/drain` - Drain current node
- `POST /api/undrain` - Undrain current node
- `POST /api/drain/<hostname>` - Drain specific node
- `POST /api/undrain/<hostname>` - Undrain specific node
- `GET /api/drain/status` - Check drain status of current node
- `GET /api/drain/status/<hostname>` - Check drain status of specific node

### Configuration Generation
- `GET /api/dhcp-config` - Generate DHCP static host configuration
- `GET /api/hosts` - Generate /etc/hosts format entries

### Autoinstall Support
- `GET /autoinstall/user-data` - Dynamic cloud-init configuration
- `GET /autoinstall/meta-data` - Empty meta-data for autoinstall

## Command Line Tools

The YCluster management tools are consolidated under the `ycluster` CLI, which provides a unified interface for all cluster operations.

### Getting Started
```bash
# Show all available commands
ycluster --help
```

Tab completion for bash is installed automatically by the ansible playbooks.

### Cluster Health and Status
```bash
# Comprehensive cluster health check
ycluster cluster status

# Alternative health check command
ycluster cluster health

# Populate local node information in etcd
ycluster cluster populate-local-node
```

The cluster status check shows:
- Node status and reachability
- Service health across all nodes
- Leadership status
- VIP assignments
- Certificate expiry
- Clock synchronization

### DHCP and Node Management
```bash
# List all node allocations
ycluster dhcp list allocations

# List DHCP leases
ycluster dhcp list leases

# List both allocations and leases
ycluster dhcp list all

# Delete allocation by hostname or MAC address
ycluster dhcp delete <hostname_or_mac>

# Reserve a hostname slot so auto-allocation skips it (e.g. keep nas2 unused)
ycluster dhcp reserve <hostname> [--note <text>]
ycluster dhcp unreserve <hostname>

# Update static DNS hosts from etcd
ycluster dhcp update-hosts
```

### Site-Local DNS Names
```bash
# Declare a site (named IPv4 network) for <hostname>.<site>.xc records
ycluster site add <label> <cidr> [<cidr>...]
ycluster site list [--json]
ycluster site remove <label>
```
Node IPv4 addresses come from the inventory collector (`ycluster inventory
collect`, run by `admin/collect-hardware-facts*.yml`); `site add`/`site
remove` re-match the addresses already stored in the hardware facts. See
`docs/operations/wireguard.md`.

### TLS Certificate Management
```bash
# Generate self-signed certificate
ycluster tls generate --common-name cluster.local --san 10.0.0.254 --san localhost

# Set common name for future certificate generation
ycluster tls set-common-name your-domain.com

# Get current common name
ycluster tls get-common-name

# Set certificate from files
ycluster tls set --cert-file cert.pem --key-file key.pem

# Get current certificate information
ycluster tls get

# Delete certificate
ycluster tls delete

# Fetch certificates from etcd to nginx
ycluster tls fetch-certs
```

### HTTPS Domain Configuration
```bash
# Set primary domain
ycluster https set-domain your-domain.com

# Add domain alias
ycluster https add-alias www.your-domain.com

# Remove domain alias
ycluster https remove-alias www.your-domain.com

# Set email for Let's Encrypt
ycluster https set-email your-email@example.com

# Show current configuration
ycluster https get

# List all configured domains
ycluster https list-domains

# Delete HTTPS configuration
ycluster https delete
```

### Let's Encrypt Certificate Management
```bash
# Check certificate status and configuration
ycluster certbot status

# Obtain new certificate (test mode)
ycluster certbot obtain --test

# Obtain production certificate
ycluster certbot obtain

# Obtain certificate non-interactively
ycluster certbot obtain --non-interactive

# Renew existing certificates
ycluster certbot renew

# Renew certificates non-interactively
ycluster certbot renew --non-interactive

# List certificate details
ycluster certbot list

# Revoke certificate
ycluster certbot revoke <domain>

# Delete certificate
ycluster certbot delete <domain>

# Update nginx configuration with domain from etcd
ycluster certbot update-nginx
```

### WireGuard Overlay (Remote Nodes)
```bash
# One-time: configure server keypair and public endpoint(s)
# Port defaults to 51820 if omitted. Multiple endpoints may be given;
# only the first is used by clients today (failover is a TODO).
ycluster wg init vpn.your-domain.com:51820

# Show current server state (privkey redacted)
ycluster wg show

# List peers (optionally filtered)
ycluster wg list
ycluster wg list --pending
ycluster wg list --approved

# Approve a pending peer — triggers wg syncconf on this core node
ycluster wg approve <hostname>

# Revoke without forgetting the node allocation
ycluster wg revoke <hostname>

# Delete the peer AND its underlying hostname/IP allocation
ycluster wg delete <hostname>

# Apply etcd state to live wg0 (normally driven by the VIP-aware timer)
ycluster wg reconcile
ycluster wg reconcile --up     # wg-quick up if not running, then sync
ycluster wg reconcile --down   # wg-quick down

# Print rendered config for debugging
ycluster wg render                     # server wg0.conf
ycluster wg render --client <hostname> # client wg0.conf (w/ __PRIVATE_KEY__ placeholder)
```

On the remote box being onboarded, run:
```bash
# Normal remote Linux node (installs admin user + SSH key so Ansible can reach it)
curl https://admin.your-domain.com/bootstrap/wg | sudo bash -s -- --type compute

# Linux dev VM (skip hostname/admin-user/SSH changes; type defaults to `dev`)
curl https://admin.your-domain.com/bootstrap/wg | sudo bash -s -- --dev

# Remote macOS node (requires Homebrew; installs LaunchDaemon for persistence)
curl https://admin.your-domain.com/bootstrap/wg-macos | sudo bash

# macOS dev host
curl https://admin.your-domain.com/bootstrap/wg-macos | sudo bash -s -- --dev
```

### Frontend Node Management
```bash
# List frontend nodes
ycluster frontend list

# Add frontend node
ycluster frontend add f1 your-server.com --description "External server"

# Delete frontend node
ycluster frontend delete f1

# Show frontend node details
ycluster frontend show f1
```

### Storage Management
```bash
# Start user RBD volume (acquire lock and mount)
ycluster storage rbd start

# Start with LUKS passphrase instead of Clevis
ycluster storage rbd start -K

# Stop user RBD volume (unmount and release lock)
ycluster storage rbd stop

# Show current volume status
ycluster storage rbd status

# Test if volume can be decrypted
ycluster storage rbd check

# Test decryption with LUKS passphrase
ycluster storage rbd check -K

# Ensure Clevis binding is correct
ycluster storage rbd bind -k /path/to/passphrase/file
```

## Node Types and IP Allocation

### Adding Nodes

#### Storage

Provision the node via PXE boot and autoinstall.  The node will automatically be classified as a storage node based on its MAC address prefix and allocated a hostname from the `s1` to `s20` range.  You can verify that the node has been allocated an address in the expected range with `ycluster dhcp list all`.

#### MacOS

Allocate a hostname.  On a core node, run `ycluster dhcp list all` and select a new hostname from the `m1` to `m20` range.  Set this hostname on the macOS node and connect the node to the network.  You can verify that the node has been allocated an address in the expected range with `ycluster dhcp list all`.

Copy the SSH public key from a core node to the macOS node to allow SSH access.

#### Remote (WireGuard)

Remote machines on the public internet join via the wg overlay. On the remote host:

```bash
# Linux
curl https://admin.your-domain.com/bootstrap/wg | sudo bash -s -- --type compute

# macOS (requires Homebrew for the invoking user)
curl https://admin.your-domain.com/bootstrap/wg-macos | sudo bash
```

Both scripts allocate a cluster hostname+IP in `10.0.1.0/24`, generate a wg keypair, register it as pending, and poll for approval. On a core node:

```bash
ycluster wg list --pending
ycluster wg approve <hostname>
```

Once approved the remote host brings up `wg0` (Linux: `wg-quick@wg0` systemd unit; macOS: LaunchDaemon at `/Library/LaunchDaemons/xc.ycluster.wg.plist`), installs the admin SSH key (unless `--dev`), and is reachable from the rest of the cluster like any physical node. Prereqs: `ycluster wg init <endpoint>` must have been run, `/cluster/https/domain` set, and inbound UDP/51820 must reach the current gateway-VIP holder. See the WireGuard Overlay section in `ARCHITECTURE.md` for the design.

```bash
cat /var/www/html/ansible_ssh_key.pub # FIXME use curl after fixing web service
ssh user@m1
sudo su -
mkdir -p .ssh
echo "..." >> .ssh/authorized_keys
chmod 700 .ssh
chmod 600 .ssh/authorized_keys
```

### Automatic Node Detection
Nodes are automatically classified based on MAC address prefixes:
- **Storage nodes** (s1-s20): MAC addresses starting with `58:47:ca`
- **Compute nodes** (c1-c20): All other MAC addresses
- **macOS nodes** (m1-m20): Manual classification available
- **Dev nodes** (d1-d30): Only via the WireGuard bootstrap flow (`--dev`); used for remote scratch VMs that should not receive the hostname/admin-user/SSH mutations a real remote node gets.

### IP Address Ranges
- **Storage**: 10.0.0.11-30 (s1-s20)
- **Compute**: 10.0.0.51-70 (c1-c20)
- **macOS**: 10.0.0.71-90 (m1-m20)
- **Nvidia**: 10.0.0.111-130 (nv1-nv20)
- **NAS**: 10.0.0.131-140 (nas1-nas10)
- **AMT interfaces**: 10.10.10.x (hostname + 'a' suffix)
- **WireGuard peer subnet**: 10.0.1.0/24 — any node onboarded via the wg bootstrap keeps its type-prefixed hostname but lives in this /24 (e.g. a wg-bootstrapped compute `c5` sits at `10.0.1.55` instead of `10.0.0.55`). Dev nodes (`d1..d30`) are wg-only and occupy `10.0.1.201-230`.

### Interface Configuration
Each node type has predefined network interface mappings:

**Storage Nodes:**
- Cluster: `enp2s0f0np0`
- Uplink: `enp87s0`
- AMT: `enp89s0`

**Compute Nodes:**
- Cluster: `enp1s0f0`
- Uplink: `enp1s0f1`
- AMT: `enp1s0f2`

**macOS Nodes:**
- Cluster: `en0`
- Uplink: `en1`
- AMT: `en2`

### Uplink Network Configuration

Core nodes (s1-s3) can be configured with either DHCP or static IP for their uplink interface. Each node can have independent settings (different subnets, gateways, DNS).

Configuration is in `group_vars/core.yml` (defaults) and `host_vars/<hostname>.yml` (per-node overrides):

```yaml
# group_vars/core.yml - defaults
uplink_dhcp: true  # Use DHCP by default

# host_vars/s1.yml - static IP example
uplink_dhcp: false
uplink_address: "192.168.1.11/24"
uplink_gateway: "192.168.1.1"
uplink_dns: ["8.8.8.8", "8.8.4.4"]
```

### Uplink Service VIP

A shared VIP can be configured on the uplink subnet for incoming HTTP connections. This VIP is served by the current storage leader via keepalived.

Configuration:
1. Set `uplink_service_ip` and `uplink_service_prefix` in `group_vars/core.yml`
2. Set `uplink_service_participant: true` in `host_vars` for nodes on that subnet

```yaml
# group_vars/core.yml
uplink_service_ip: "192.168.1.100"
uplink_service_prefix: 24

# host_vars/s1.yml (on 192.168.1.0/24 subnet)
uplink_service_participant: true

# host_vars/s3.yml (different subnet - don't participate)
uplink_service_participant: false
```

Only nodes whose uplink is on the same subnet as the service IP should participate. The VIP automatically moves to the new storage leader during failover.

## Leadership and High Availability

### Storage Leader
The storage leader runs:
- PostgreSQL database
- Qdrant vector database
- Docker registry
- frp client (for external access)

### DHCP Leader
The DHCP leader runs:
- DHCP server with health monitoring
- Dynamic hostname allocation
- Lease management

### Leader Election
- **etcd-based**: Uses etcd for distributed leader election
- **Automatic failover**: Leaders are automatically elected on failure
- **Drain support**: Nodes can be drained to prevent leader election
- **Health monitoring**: Continuous health checks ensure leader availability

## Maintenance Operations

### Node Draining
Draining a node prevents it from becoming a leader and allows for maintenance:

```bash
# Drain a node (via web interface or API)
curl -X POST https://admin.your-domain.com/api/drain/s1

# Undrain a node
curl -X POST https://admin.your-domain.com/api/undrain/s1
```

### Certificate Renewal
Certificates are automatically monitored and can be renewed:

```bash
# Check certificate status
certbot-manager status

# Force renewal
certbot-manager renew --non-interactive
```

### Service Health Monitoring
Each service has specific health check criteria:
- **Healthy**: Service running and functional
- **Degraded**: Service running but with issues
- **Unhealthy**: Service not running or failing
- **Not Required**: Service not needed on this node
- **Error**: Health check failed

## Troubleshooting

### Common Issues

**Split-brain Detection:**
Services running on non-leader nodes are flagged as unhealthy to prevent split-brain scenarios.

**Clock Skew:**
- Warning: >100ms offset
- Critical: >1000ms offset
- Uses NTP protocol to check against VIP (10.0.0.254)

**Certificate Expiry:**
- Warning: <30 days until expiry
- Critical: <7 days until expiry
- Expired: Certificate has expired

**VIP Failover:**
Virtual IPs automatically fail over between nodes using keepalived. The dashboard shows which node currently holds each VIP.

### Log Locations
- **Admin API**: Check systemd journal for admin-api service
- **DHCP Server**: Check systemd journal for dhcp-server service or health endpoint
- **Leader Election**: Check systemd journal for leader election services
- **Certificate Management**: Check systemd journal for certbot services

## Security

### TLS Certificates
- **Self-signed**: Generated automatically for initial setup
- **Let's Encrypt**: Production certificates with automatic renewal
- **Storage**: Certificates stored in etcd for cluster-wide access

### Network Security
- **Internal communication**: Services communicate over cluster network
- **External access**: Controlled via frp reverse proxy
- **AMT interfaces**: Separate network segment for out-of-band management

### Access Control
- **SSH keys**: Automatically deployed during node provisioning
- **Service isolation**: Services run with appropriate user privileges
- **Network segmentation**: Separate networks for different traffic types

## CLI Command Reference

The `ycluster` command provides comprehensive tab completion.

### Ansible Vault

#### Vault file layout

The real vault files live in `config/vault/` (outside the ansible tree and
gitignored). The paths Ansible expects under `config/ansible/group_vars/` are
symlinks into `config/vault/`:

```
config/ansible/group_vars/all/vault.yml     -> ../../vault/all.yml
config/ansible/group_vars/storage/vault.yml -> ../../vault/storage.yml
```

The symlinks themselves are tracked in git; their targets are not. On a fresh
checkout you must populate `config/vault/*.yml` (encrypted with
`ansible-vault`) before any playbook that references `vault_*` vars will run.

Create a vault password:

```shell
set -C
touch /run/shm/.vault-pass
chmod 600 /run/shm/.vault-pass
openssl rand -base64 30 > /run/shm/.vault-pass
export ANSIBLE_VAULT_PASSWORD_FILE=/run/shm/.vault-pass
```

BACKUP THE PASSWORD FILE `/run/shm/.vault-pass` in a secure place!

```shell
ansible-vault create group_vars/all/vault.yml
# or later
ansible-vault edit group_vars/all/vault.yml
```

Put something like this in the vault file:

```yaml
vault_secrets_volume_key: "XXX"
vault_user_volume_key: "YYY"
```

where XXX and YYY can be generated with something like:

```shell
openssl rand -base64 30
```
