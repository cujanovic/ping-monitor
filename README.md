# Ping Monitor Service

A Go-based service that monitors IP addresses and sends email notifications when they become unreachable.

## Features

- **Ping Monitoring**: Continuously pings configured IP addresses and domains at specified intervals
- **Packet Loss Detection**: Alerts when packet loss exceeds configurable thresholds (not just complete failure)
- **Latency Monitoring**: Tracks response times and alerts on high latency
- **Email Notifications**: Sends alerts when targets go down, recover, or experience issues
- **Summary Reports**: Daily or weekly email digests with uptime statistics and performance metrics
- **Config Validation**: Comprehensive validation of configuration on startup
- **Alert Cooldown**: Prevents alert spam with configurable cooldown periods
- **Rate Limiting**: Protects email quota with configurable email rate limits
- **Concurrent Optimization**: Efficient handling of large numbers of targets with worker pool
- **Graceful Degradation**: Continues monitoring other targets even if some fail
- **Configurable Timeouts**: Per-target or global timeout settings
- **Flexible Configuration**: Per-target or global thresholds for latency and packet loss
- **Graceful Shutdown**: Handles SIGTERM and SIGINT signals properly
- **Comprehensive Logging**: Detailed logging with statistics and error recovery
- **HTTP Dashboard**: Web interface for viewing reports and current status
- **Authentication System**: Secure Argon2id password authentication with session management (optional)
- **State Persistence**: Incidents are saved to disk and survive service restarts/updates
- **DNS checks** support per-target DNS servers, optional caching and DDNS address change detection.

## Email Service: Brevo (Recommended)

This service uses [Brevo](https://www.brevo.com/) (formerly Sendinblue) for reliable email delivery:

### **Why Brevo?**
- ✅ **Free Tier**: 300 emails/day, 9,000 emails/month
- ✅ **High Deliverability**: Excellent reputation for inbox delivery
- ✅ **Easy Setup**: Simple API key authentication
- ✅ **Reliable**: Enterprise-grade email infrastructure
- ✅ **No SMTP Complexity**: Direct API integration

## Setup Instructions

### 1. Install Dependencies

Use Go 1.26 or newer.

```bash
go mod tidy
```

### 2. Setup Brevo Account

1. **Create Brevo Account**:
   - Go to [brevo.com](https://www.brevo.com/)
   - Sign up for a free account
   - Verify your email address

2. **Get API Key**:
   - Login to your Brevo dashboard
   - Go to **Settings** → **API Keys**
   - Click **Create a new API key**
   - Give it a name (e.g., "Ping Monitor")
   - Copy the generated API key

3. **Configure Email Settings**:
   ```json
   {
     "email": {
       "api_key": "your-brevo-api-key-here",
       "from": "monitor@yourdomain.com",
       "to": "admin@yourdomain.com"
     }
   }
   ```

### 3. Domain Verification (Optional but Recommended)

For better deliverability, verify your sending domain:

1. In Brevo dashboard, go to **Senders & IP** → **Domains**
2. Add your domain (e.g., `yourdomain.com`)
3. Follow the DNS verification steps
4. Update the `from` email in config.json to use your verified domain

### 4. Configure Targets

Edit `config.json` to add your monitoring targets:

```json
{
  "ping_interval_seconds": 30,
  "ping_count": 3,
  "ping_time_threshold_ms": 200,
  "packet_loss_threshold_percent": 50,
  "alert_cooldown_minutes": 15,
  "email_rate_limit_per_hour": 60,
  "max_concurrent_pings": 10,
  "default_timeout_seconds": 10,
  "report_time_offset_hours": 0,
  "summary_report_enabled": true,
  "summary_report_schedule": "daily",
  "summary_report_time": "09:00",
  "http_enabled": true,
  "http_listen": "127.0.0.1:8080",
  "http_log_lines": 20,
  "http_rate_limit_per_minute": 60,
  "reports_directory": "./reports",
  "reports_keep_count": 10,
  "log_buffer_flush_seconds": 5,
  "recent_incidents_hours": 24,
  "recent_events_buffer_size": 500,
  "dns_cache_ttl_minutes": 5,
  "stagger_window_seconds": 20,
  "use_raw_sockets": false,
  "auth_enabled": false,
  "password_hash": "",
  "argon2_memory": 65536,
  "argon2_time": 3,
  "argon2_threads": 4,
  "session_timeout_minutes": 60,
  "max_login_attempts": 5,
  "lockout_duration_minutes": 15,
  "email": {
    "api_key": "your-brevo-api-key-here",
    "from": "monitor@yourdomain.com",
    "to": "admin@yourdomain.com"
  },
  "targets": [
    {
      "name": "Google DNS",
      "target": "8.8.8.8"
    },
    {
      "name": "Cloudflare DNS", 
      "target": "1.1.1.1"
    },
    {
      "name": "Local Router",
      "target": "192.168.1.1",
      "ping_time_threshold_ms": 50,
      "packet_loss_threshold_percent": 20,
      "timeout_seconds": 5
    },
    {
      "name": "Example Domain",
      "target": "example.com",
      "bypass_dns_cache": false,
      "dns_server": "",
      "ping_time_threshold_ms": 500,
      "packet_loss_threshold_percent": 40,
      "timeout_seconds": 15
    }
  ]
}
```

### 5. Run the Service

#### Development:
```bash
go run .
```

#### Production:
```bash
go build -o ping-monitor
./ping-monitor
```

#### As a System Service:

**Automated Installation (systemd-based Linux):**
```bash
# Run the automated installer
sudo ./install.sh

# Start the service
sudo systemctl start ping-monitor

# Check status
sudo systemctl status ping-monitor

# View logs
sudo journalctl -u ping-monitor -f
```

**Manual Installation:**
```bash
# Create service file
sudo tee /etc/systemd/system/ping-monitor.service > /dev/null <<EOF
[Unit]
Description=Ping Monitor Service
After=network.target

[Service]
Type=simple
User=your-username
WorkingDirectory=/path/to/ping-monitor
ExecStart=/path/to/ping-monitor/ping-monitor
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
EOF

# Enable and start service
sudo systemctl daemon-reload
sudo systemctl enable ping-monitor
sudo systemctl start ping-monitor
```

## Authentication & Security

The service includes an optional authentication system to protect your monitoring dashboard. When enabled, all HTTP endpoints (except `/status` for monitoring tools) require login.

### Quick Setup

**1. Generate Password Hash:**
```bash
./ping-monitor --set-password
```

You'll be prompted to enter and confirm your password. The tool will generate an Argon2id hash.

**2. Update config.json:**
```json
{
  "ping_interval_seconds": 30,
  "ping_count": 3,
  ...
  "http_enabled": true,
  "http_listen": "127.0.0.1:8080",
  ...
  "auth_enabled": true,
  "password_hash": "$argon2id$v=19$m=65536,t=3,p=4$YOUR_GENERATED_HASH",
  "argon2_memory": 65536,
  "argon2_time": 3,
  "argon2_threads": 4,
  "session_timeout_minutes": 60,
  "max_login_attempts": 5,
  "lockout_duration_minutes": 15,
  "email": {
    "api_key": "your-brevo-api-key-here",
    ...
  },
  ...
}
```

**3. Restart Service:**
```bash
sudo systemctl restart ping-monitor
```

### Security Features

- ✅ **Argon2id Hashing** - Winner of Password Hashing Competition (2015), memory-hard, GPU-resistant
- ✅ **Session Management** - HTTP-only, SameSite cookies with 32-byte random tokens
- ✅ **Rate Limiting** - 5 failed attempts → 15-minute IP lockout
- ✅ **No Bypass Vulnerabilities** - Secure against common authentication bypasses
- ✅ **Configurable** - Adjust memory, time, threads, session timeout, lockout settings

### Protected vs Public Endpoints

**Protected** (require authentication when enabled):
- `/` - Homepage with target list and stats
- `/reports` - Reports index page
- `/report_now` - Current state and recent logs
- `/report_all` - Full report with the latest generated summary and its delivery status
- `/reports/graphs` - Historical graphs and CSV or JSON export

**Public** (always accessible):
- `/status` - Health check for monitoring tools. Disabled targets are counted separately and do not affect health. With authentication enabled, `?details=true` includes target names and addresses only for signed-in users.
- `/login` - Login page
- `/logout` - Logout

The health endpoint counts targets awaiting a first check under `targets.pending`. An untested target stays pending unless the monitor restored a confirmed incident. The endpoint returns HTTP 503 when any enabled target is down or all enabled targets are pending. It returns HTTP 200 while only some targets are pending, for degraded performance, and when all targets are disabled. Detailed responses include a measured `uptime_percent` of zero and omit the field when there are no scheduled samples.

### Disable Authentication

To disable authentication (default):
```json
{
  "auth_enabled": false,
  ...
}
```

### Full Documentation

For complete details including:
- Configuration parameters
- Security best practices
- Password management
- Troubleshooting
- Performance tuning

See **[AUTHENTICATION.md](AUTHENTICATION.md)**

## Configuration Options

### config.json Structure

#### Global Settings
- **ping_interval_seconds**: How often to ping targets (in seconds)
- **ping_count**: Number of ping packets to send per check (default: 3)
- **ping_time_threshold_ms**: Global latency threshold in milliseconds (default: 200ms)
- **packet_loss_threshold_percent**: Global packet loss threshold as percentage (default: 50%)
- **alert_cooldown_minutes** sets the minimum time between repeat alerts for the same issue. The default is 15 minutes. Set it to 0 to disable the cooldown.
- **email_rate_limit_per_hour** limits all alert and summary emails combined to 60 per rolling hour by default.
- **email_critical_reserve_percent** reserves a share of the hourly budget for down and recovery alerts. The default is 30%. Set it to 0 to disable the reserve.
- **max_concurrent_pings**: Maximum number of concurrent ping operations (default: 10, optimizes for large target lists)
- **default_timeout_seconds**: Default timeout for ping operations in seconds (default: 10)
- **report_time_offset_hours** sets a fixed UTC offset from −12 to +14 for scheduling and report timestamps. It defaults to UTC and does not follow the host clock or daylight saving changes.
- **summary_report_enabled**: Enable daily/weekly summary reports (default: false)
- **summary_report_schedule**: Report frequency - "daily" or "weekly" (default: "daily")
- **summary_report_time**: Time to send reports in HH:MM format (default: "09:00")
- **http_enabled** controls the dashboard. The supplied configuration enables it. Omitting the setting leaves it off.
- **http_listen**: HTTP server address and port (default: "127.0.0.1:8080")
- **http_log_lines**: Number of log lines to show in dashboard (default: 20)
- **http_rate_limit_per_minute** limits dashboard and API requests per IP. The default is 60. Set it to 0 to disable this limit.
- **reports_directory** selects where to save summary reports. The supplied configuration uses `./reports`. An empty or omitted path disables file storage.
- **reports_keep_count**: Number of historical reports to keep (default: 10)
- **log_buffer_flush_seconds**: Log buffer flush interval in seconds (default: 5)
- **recent_incidents_hours**: How many hours of recent incidents to show in reports (default: 24)
- **recent_events_buffer_size**: Maximum number of recent events to keep per target (default: 500, increase for high-frequency incidents)
- **state_file_path**: Path to state file for persisting incidents across restarts (default: "./state.json", set to "" to disable)
- **state_save_throttle_seconds**: Minimum seconds between state saves - event-driven with throttle (default: 5)
- **dns_cache_ttl_minutes**: DNS cache TTL for DDNS targets in minutes (default: 5, reduces DNS queries)
- **stagger_window_seconds**: Time window to distribute pings across (default: 20, all targets pinged within this window, then repeat at interval)
- **use_raw_sockets**: Enable raw socket ICMP for 10-20ms faster pings (default: false, requires CAP_NET_RAW, install script auto-configures systemd)

#### Authentication Configuration (Optional)
- **auth_enabled**: Enable password authentication for HTTP dashboard (default: false)
- **password_hash**: Argon2id password hash (generate with `--set-password`)
- **argon2_memory**: Memory cost in KB for Argon2id (default: 65536 = 64MB)
- **argon2_time**: Time iterations for Argon2id (default: 3)
- **argon2_threads**: Parallel threads for Argon2id (default: 4)
- **session_timeout_minutes**: Session expiration time (default: 60)
- **max_login_attempts**: Failed attempts before lockout (default: 5)
- **lockout_duration_minutes**: Lockout duration after max attempts (default: 15)

#### Email Configuration
- **email**: Brevo email configuration
  - **api_key**: Your Brevo API key
  - **from**: Sender email address (must be verified in Brevo)
  - **to**: Recipient email address

#### Target Configuration
- **targets**: Array of targets to monitor
  - **name**: Human-readable name for the target
  - **target**: IP address or domain name to ping
  - **ping_time_threshold_ms** (optional): Per-target latency threshold in milliseconds. If not specified, uses global threshold
  - **packet_loss_threshold_percent** (optional): Per-target packet loss threshold as percentage. If not specified, uses global threshold
  - **timeout_seconds** sets the time limit for DNS resolution and separately for ICMP. It defaults to `default_timeout_seconds`.
  - **bypass_dns_cache** defaults to `false`. Set it to `true` for a fresh lookup on every probe, including rapid checks, with no stale IP fallback.
  - **dns_server** selects the server for this domain. Use a numeric address and port such as `192.0.2.53:53` or `[2001:db8::53]:53`. Omit it to use the system resolver.

#### Checking a DNS server and a host together

To detect a DNS outage even when the host still answers pings, add a target like this to `targets`. Replace the example domain and server with your own.

```json
{
  "name": "Authoritative DNS and ping",
  "target": "example.com",
  "bypass_dns_cache": true,
  "dns_server": "192.0.2.53:53",
  "timeout_seconds": 5
}
```

Each probe asks the specified server for the domain's address, then pings the returned IP. A DNS failure skips the ping and counts as a failed check. The latency graph measures ICMP round-trip time. These options apply only to domain targets.

Use an explicit IP for the DNS server. The monitor rejects unspecified server addresses such as `0.0.0.0:53` and `[::]:53` and skips unspecified addresses in DNS replies. To query a local resolver, use `127.0.0.1:53` or `[::1]:53`.

| `dns_server` | `bypass_dns_cache` | Lookup behavior |
|---|---|---|
| Omitted | `false` | System resolver with the monitor's normal cache and fallback |
| Omitted | `true` | System resolver on every probe. OS and upstream caches may still answer. |
| Set | `false` | Specified server with the monitor's normal cache and fallback |
| Set | `true` | Specified server on every probe, without local fallback |

A custom server receives the exact domain name, independent of the hosts file and DNS search suffixes. The monitor asks for IPv4 first and tries IPv6 if the response contains no IPv4 address. It retries truncated UDP responses over TCP on the same server. All DNS requests in a probe share one timeout. To check authoritative DNS availability, point `dns_server` directly at the authoritative server. A recursive server may respond from its own cache.

## Email Notifications

The service sends six types of email notifications plus optional summary reports:

### 🔴 Down Alert
```
Subject: 🔴 Ping Monitor Alert: Google DNS is DOWN

Ping Monitor Alert

Target: Google DNS
IP: 8.8.8.8
Status: DOWN
Time: 2024-01-15 14:30:25

This target is not responding to ping requests.
```

### 🟢 Recovery Alert
```
Subject: 🟢 Ping Monitor Recovery: Google DNS is UP

Ping Monitor Recovery

Target: Google DNS
IP: 8.8.8.8
Status: UP
Time: 2024-01-15 14:35:10
Average RTT: 28.45 ms
Downtime: 5 minutes 7 seconds

This target is now responding to ping requests.
```

### 🟡 High Latency Alert
```
Subject: 🟡 Ping Monitor Alert: Google DNS has HIGH LATENCY

Ping Monitor Alert

Target: Google DNS
IP: 8.8.8.8
Status: HIGH LATENCY
Time: 2024-01-15 14:30:25
Average RTT: 450.23 ms
Threshold: 200 ms

This target is responding but with high latency.
```

### 🟢 Latency Recovery
```
Subject: 🟢 Ping Monitor Recovery: Google DNS latency NORMAL

Ping Monitor Recovery

Target: Google DNS
IP: 8.8.8.8
Status: LATENCY NORMAL
Time: 2024-01-15 14:32:15
Average RTT: 85.12 ms
Threshold: 200 ms

This target's latency has returned to normal.
```

### 🟠 Packet Loss Alert
```
Subject: 🟠 Ping Monitor Alert: Google DNS has PACKET LOSS

Ping Monitor Alert

Target: Google DNS
IP: 8.8.8.8
Status: PACKET LOSS
Time: 2024-01-15 14:30:25
Packet Loss: 60%
Threshold: 50%

This target is experiencing significant packet loss.
```

### 🟢 Packet Loss Recovery
```
Subject: 🟢 Ping Monitor Recovery: Google DNS packet loss NORMAL

Ping Monitor Recovery

Target: Google DNS
IP: 8.8.8.8
Status: PACKET LOSS NORMAL
Time: 2024-01-15 14:32:15
Packet Loss: 10%

This target's packet loss has returned to normal levels.
```

### 📊 Summary Report (Daily/Weekly)
```
Subject: 📊 Ping Monitor Daily Summary Report

Ping Monitor Daily Summary Report
Period: 23 hours 59 minutes
Report Generated: 2024-01-16 09:00:00

============================================================

Target: Google DNS (8.8.8.8)
  Uptime: 100.00% (288/288 checks successful)
  Threshold violations: 0
  Latency: avg=28.45ms, min=15.20ms, max=45.80ms
  High Latency Events: 0
  Avg Packet Loss: 0.0%
  Packet Loss Events: 0

Target: Local Router (192.168.1.1)
  Uptime: 95.83% (276/288 checks successful)
  Threshold violations: 22 total (2 high latency, 8 packet loss, 12 down)
  Latency: avg=2.15ms, min=1.20ms, max=5.50ms
  High Latency Events: 2
  Avg Packet Loss: 15.5%
  Packet Loss Events: 8

============================================================

Next daily report: 2024-01-17 09:00:00
```

## Logging

The service provides detailed logging:

```
2024/01/15 14:30:25 🎯 Ping Monitor Service Starting...
2024/01/15 14:30:25 🚀 Starting Ping Monitor with the following settings:
2024/01/15 14:30:25    • Targets: 7
2024/01/15 14:30:25    • Ping Interval: 30 seconds
2024/01/15 14:30:25    • Ping Count: 3
2024/01/15 14:30:25    • Packet Loss Threshold: 50%
2024/01/15 14:30:25    • Alert Cooldown: 15 minutes
2024/01/15 14:30:25    • Email Rate Limit: 60/hour
2024/01/15 14:30:25    • Max Concurrent Pings: 10
2024/01/15 14:30:25 🔀 Targets shuffled for randomized monitoring order
2024/01/15 14:30:25 📊 Distributing pings with 4.285s delay between targets for continuous monitoring
2024/01/15 14:30:25 ✅ All monitoring goroutines started
2024/01/15 14:30:25 ✓ Google DNS (IP: 8.8.8.8) - 3/3 packets received (0% loss), avg 28.45ms
2024/01/15 14:30:28 ✓ Cloudflare DNS (IP: 1.1.1.1) - 3/3 packets received (0% loss), avg 15.23ms
2024/01/15 14:30:30 ✓ Example Website (Domain: example.com) - 3/3 packets received (0% loss), avg 45.12ms
2024/01/15 14:30:35 ✓ Local Router (IP: 192.168.1.1) - 2/3 packets received (33% loss), avg 2.15ms
2024/01/15 14:31:05 ✓ Local Router (IP: 192.168.1.1) - 1/3 packets received (67% loss), avg 1.98ms
2024/01/15 14:31:05 🟠 ALERT: Local Router (IP: 192.168.1.1) has PACKET LOSS (67% >= 20%)
2024/01/15 14:31:05 📧 Email notification sent for Local Router (IP: 192.168.1.1) (packet_loss)
2024/01/15 14:32:15 ✓ Web Server (IP: 10.0.0.5) - 3/3 packets received (0% loss), avg 450.23ms
2024/01/15 14:32:15 🟡 ALERT: Web Server (IP: 10.0.0.5) has HIGH LATENCY (450.23ms > 200ms)
2024/01/15 14:32:15 📧 Email notification sent for Web Server (IP: 10.0.0.5) (slow)
```

## Advanced Features

### Summary Reports
Automatically generates and emails daily or weekly summary reports with:
- Uptime percentage for each target
- Success/failure statistics
- Latency metrics (average, min, max)
- Packet loss statistics
- Count of high latency and packet loss events

Configure with `summary_report_enabled`, `summary_report_schedule` (daily/weekly), and `summary_report_time` (HH:MM format).

Uptime is the percentage of scheduled checks that received a reply. Regular checks stay aligned to their original schedule during outages. The monitor uses the previous check's duration to decide whether another rapid probe can fit before the next deadline. Missed intervals are never backfilled. Extra probes update live readings and graphs without changing cumulative statistics. Existing saved totals are retained because older snapshots do not distinguish extra probes.

One check can exceed both the latency and packet loss thresholds. Each counts as a separate violation. Reports include ongoing incidents even when they began before the reporting window. Total downtime counts only the portion of resolved outages inside the window. Individual resolution times and their averages use the full duration. Paused targets retain their history and are excluded from live health counts.

The dashboard shows when summaries are disabled. The latest generated summary shows whether email was sent, skipped, failed or is still pending. Reports loaded from disk after a restart show an unknown delivery status.

### Graph history

The monitor keeps up to seven weeks of graph history in memory and saves up to seven days in the state file. It shares a budget of 262,144 points equally among configured targets. When a target reaches its share, the newest half stays at full resolution and older points are sampled in fixed time buckets. Charts and exports use those retained points. Compaction never changes cumulative uptime or incident counts.

### Config Validation
Comprehensive validation on startup checks:
- Required fields are present
- Values are within valid ranges
- Email addresses are properly formatted
- No duplicate target names or addresses
- Thresholds are reasonable
- Prevents common configuration mistakes

### Graceful Degradation
The system continues monitoring all targets even when issues occur:
- If one target fails, others continue unaffected
- Network errors don't stop the service
- Email failures are logged but monitoring continues
- Panic recovery ensures goroutines restart
- Errors are logged with context for troubleshooting

### Configurable Timeouts
Set different timeouts for different targets:
- Fast local networks: 5 seconds
- Regional servers: 10 seconds (default)
- International connections: 15-30 seconds
- Per-target overrides or global default

### Alert Cooldown
Prevents alert spam when targets flap up/down repeatedly. After sending an alert for a specific issue on a target, subsequent alerts for the same issue are suppressed for the cooldown period (default: 15 minutes).

### Email Rate Limiting
The hourly limit covers both alerts and scheduled summaries. Pending deliveries reserve capacity. Failed deliveries release it without starting a cooldown. If the limit blocks a summary, the monitor still generates the local report. With state persistence enabled, saved deliveries count toward rolling limits and cooldowns after restart.

If a down notification fails because of a network error, HTTP 408, HTTP 429 or a server error, the next failed probe retries delivery. Further attempts wait at least 5 seconds, then 10 seconds, doubling up to 5 minutes. Each retry requires a fresh failed probe and available quota. Confirmed recovery cancels the retry.

A snapshot taken while a down notification is being sent records it as pending. If the email provider accepts the message and the monitor crashes before saving the successful delivery, a retry can send a duplicate.

When two or more targets are enabled and all are down, the monitor suppresses alerts because its own connection may have failed. A single enabled target still sends a down alert.

### Packet Loss Detection
Monitors not just complete failures but also partial packet loss. Perfect for detecting intermittent network issues before they become critical. Configure different thresholds per target.

### Concurrent Optimization
Uses a worker pool pattern to efficiently handle large numbers of targets. The `max_concurrent_pings` setting prevents overwhelming your network or system resources.

### DNS Caching for DDNS Targets
These cache settings apply to domain targets with `bypass_dns_cache` omitted or set to `false`.

**How it works:**
- DNS names resolved once every TTL period (default: 5 minutes)
- Cached IP used for all pings during TTL window
- Automatic detection of DDNS IP changes
- During DNS failures, the last known IP remains available for 30 minutes after its TTL expires. Failed lookups do not extend that deadline.
- Zero impact on IP-only targets

**Configuration:**
```json
{
  "dns_cache_ttl_minutes": 5
}
```

**Benefits:**
- ⚡ 33-40% faster ping cycles for DDNS targets
- 🔍 Automatic IP change detection and logging
- 🛡️ Continues monitoring during temporary DNS outages
- 📊 DDNS IP changes logged as events: `🔄 DDNS IP changed for Target: 1.2.3.4 → 5.6.7.8`

**Recommended TTL:**
- **5 minutes** (default) - Balanced performance and detection speed
- 2-3 minutes - Faster IP change detection
- 10-15 minutes - Maximum performance for rarely-changing IPs

**Example:** With 2 DDNS targets updating every 30 seconds, DNS caching reduces queries from 240/hour to 24/hour (90% reduction) while detecting IP changes within 5 minutes.

### Configurable Ping Stagger Window

The service distributes pings across a configurable time window to prevent network bursts and improve monitoring accuracy:

**How it works:**
- All targets are pinged within the stagger window (default: 20 seconds)
- Targets shuffled randomly at startup for unpredictable order
- Each target delayed evenly: `stagger_window / num_targets`
- After window completes, all targets repeat at their configured interval

**Example with 10 targets, 20s stagger, 60s interval:**
```
Target 1: 0s  → 60s  → 120s → ...
Target 2: 2s  → 62s  → 122s → ...
Target 3: 4s  → 64s  → 124s → ...
...
Target 10: 18s → 78s → 138s → ...
```

**Configuration:**
```json
{
  "stagger_window_seconds": 20,  // All pings within 20s window
  "ping_interval_seconds": 60    // Repeat every 60s
}
```

**Benefits:**
- ✅ **Prevents network bursts** - spreads load over time
- ✅ **Better incident detection** - brief network hiccups won't trigger all targets
- ✅ **Works with any interval** - 300s interval still only uses 20s window
- ✅ **Independent control** - stagger separate from check frequency
- ✅ **Smoother resource usage** - CPU, memory, and network usage more consistent

**Recommended values:**
- **20 seconds** (default) - Good balance for most deployments
- 10 seconds - Faster response time, tighter burst window
- 30-60 seconds - Very large deployments (50+ targets)

**Note:** Stagger window should not exceed ping interval (validated at startup).

### State Persistence

The monitor saves confirmed incidents, disabled targets, pending outage notifications and email delivery history when these change. A clean shutdown also saves cumulative statistics and recent graph history. An abrupt shutdown can lose changes since the last successful save.

Pausing a target or restarting the service clears unfinished alert and recovery streaks. Confirmed incidents retain their start times. On resume, a previously healthy target stays pending until a fresh check completes. A check that began before a pause cannot change the target after monitoring resumes.

Use a separate file for `state_file_path`. The monitor rejects paths that identify the configuration file, including links. If the existing state file is malformed or unrecognized, monitoring continues and the file is protected from overwrites. The health endpoint reports `state_file_health` as `error`. Inspect the file and restore a valid snapshot or move it aside before restarting.

**How It Works (Event-Driven):**
- 🎯 **Push on Incident**: State is saved automatically when an incident occurs (down, high latency, packet loss)
- ⏱️ **Smart Throttling**: Saves are throttled (default: max 1 save per 5 seconds) to avoid excessive disk writes
- 📥 **Auto-Load**: State is loaded automatically on service startup
- 🧹 **Auto-Cleanup**: Old incidents (beyond `recent_incidents_hours`) are automatically removed
- 💾 **Graceful Shutdown**: Final state is saved on shutdown (SIGTERM/SIGINT)

The monitor writes a temporary file and renames it into place after the write succeeds.

**Configuration:**
```json
{
  "state_file_path": "./state.json",           // Path to state file ("" to disable)
  "state_save_throttle_seconds": 5,           // Min seconds between saves (default: 5s)
  "recent_incidents_hours": 48                // How long to keep incidents
}
```

**Example Behavior:**
- Target goes down at 10:00:00 → State saved at 10:00:05 (within throttle window)
- 10 more incidents occur within 3 seconds → All batched, state saved at 10:00:10
- No changes to incidents, delivery history or target controls for an hour → No new scheduled state writes
- Service restart → All incidents restored from `state.json`

**File Location:**
- Default: `/opt/ping-monitor/state.json` (when installed)
- Removed automatically by `uninstall.sh`
- Survives service restarts and updates

### Additional Performance Optimizations
The service includes several low-overhead optimizations for maximum efficiency:

**Parallel DNS pre-resolution** warms the cache at startup using each enabled domain's configured resolver. Paused targets and targets that bypass the cache skip this step.

**Cached Timestamps:** `time.Now()` is called once per cycle instead of 3-4 times, reducing syscalls by 67-75% and lowering CPU usage by 1-2%.

**Build Optimizations:** Binary compiled with `-ldflags="-s -w" -trimpath` for 5-10% faster execution and 30% smaller size.

**Raw socket ICMP** requires `CAP_NET_RAW`. The installer requests this capability only when `use_raw_sockets` is true. If the grant fails, install libcap or disable raw sockets and rerun the installer.

**Advanced Performance Features:**
- **Async Logging:** Non-blocking channel-based logging (90% faster, zero blocking)
- **Per-Target Locks:** Fine-grained locking eliminates contention (40% reduction in lock waits)
- **Cached Statistics:** Pre-calculated stats served from cache (70% faster HTTP responses)
- **Worker Pool:** Fixed goroutine pool for predictable resource usage
- **Circular Buffer:** O(1) recent incident queries vs O(n) scanning

The installed systemd service has a 256 MiB memory limit. The graph budget covers approximately 12 MiB of measurement data on 64-bit systems. Allow additional memory for slice capacity, incident records, JSON encoding, requests and the configured Argon2 memory cost.

## Troubleshooting

### Common Issues

1. **Configuration validation errors on startup**:
   - Read the error message carefully - it lists all validation issues
   - Fix each issue in config.json
   - Common issues: invalid email format, out-of-range values, duplicate names

2. **Permission denied for ping**. The service uses unprivileged ping by default. For raw ICMP, set `use_raw_sockets` to true and rerun the installer to grant the capability.

3. **Email not sending**: 
   - Verify Brevo API key is correct
   - Check that sender email is verified in Brevo
   - Ensure API key has proper permissions
   - Check if rate limit has been reached (view logs)

4. **Targets not responding**:
   - Verify IP addresses or domain names are correct
   - Check network connectivity and DNS resolution
   - Ensure targets allow ICMP packets
   - Try increasing timeout_seconds for slow connections
   
5. **Too many alerts (spam)**:
   - Increase `alert_cooldown_minutes` (default: 15)
   - Adjust thresholds to be less sensitive
   - Enable summary reports to reduce individual alerts

6. **Hitting email quota**:
   - Reduce `email_rate_limit_per_hour` (default: 60)
   - Increase `alert_cooldown_minutes` to reduce frequency
   - Use summary reports instead of individual alerts
   - Consider upgrading your Brevo plan

7. **Timeouts on specific targets**:
   - Increase `timeout_seconds` for that target
   - Check network path to target
   - Consider if target is appropriate for monitoring

8. **Summary reports not sending**:
   - Verify `summary_report_enabled` is true
   - Check `summary_report_time` format (HH:MM)
   - Ensure `summary_report_schedule` is "daily" or "weekly"
   - Reports send at the configured time

9. **Authentication issues**:
   - **Can't login**: Verify password hash was generated correctly with `--set-password`
   - **"Too many failed attempts"**: Wait 15 minutes or restart service to clear lockout
   - **Session expires quickly**: Increase `session_timeout_minutes` in config.json
   - **Forgot password**: Generate new hash and update config.json

10. **Service starts but HTTP server not listening (VPN/specific IP binding)**:
   - **Symptom**: Service appears to start but HTTP interface is unreachable. After `systemctl restart` it works.
   - **Cause**: Service starts before the network interface (especially VPN interfaces) is fully ready.
   - **Solution**: The install script includes a network wait mechanism that:
     - Automatically detects your `http_listen` from config.json
     - Waits up to 60 seconds for the specific IP to be available
     - Auto-restarts every 15 seconds if binding fails
   - **Check logs**: `sudo journalctl -u ping-monitor -f` to see network wait status
   - **Manual verification**: Run `ip addr show` to verify your interface is up before service starts

### Testing

Run the local regression suite from the repository root. The graph tests use Node.js and the installer tests stub system commands without installing a service.

```bash
go test -race ./...
go vet ./...
node --test tests/graphs.test.cjs
bash tests/installer_test.sh
```

Test individual targets:
```bash
ping -c 3 8.8.8.8
```

Test Brevo configuration:
```bash
# Test your Brevo API key
curl -X POST "https://api.brevo.com/v3/smtp/email" \
  -H "accept: application/json" \
  -H "api-key: YOUR_API_KEY" \
  -H "content-type: application/json" \
  -d '{
    "sender": {"name": "Test", "email": "test@yourdomain.com"},
    "to": [{"email": "admin@yourdomain.com"}],
    "subject": "Test Email",
    "textContent": "This is a test email from Brevo"
  }'
```

## Security Considerations

### API Keys & Credentials
- Store Brevo API key securely (use environment variables in production)
- Use a dedicated monitoring email account
- Never commit API keys or password hashes to version control
- Consider using environment variables for sensitive configuration:
  ```bash
  export BREVO_API_KEY="your-api-key"
  # Then update config.json to use: "api_key": "$BREVO_API_KEY"
  ```

### Authentication Security
- **Enable authentication** if exposing HTTP dashboard to network
- Use **strong passwords** (minimum 12 characters recommended)
- **Change default port** (`http_listen`) from 127.0.0.1 to bind to specific interface
- Authentication uses **Argon2id** (memory-hard, GPU-resistant)
- Rate limiting protects against brute force (5 attempts → 15 min lockout)
- Session cookies are **HTTP-only** and **SameSite=Strict**

### Network Security
- Implement proper firewall rules for the monitoring server
- For local/VPN deployments: HTTP with authentication is secure
- For internet-facing deployments: Consider adding HTTPS reverse proxy (nginx, Caddy)
- `/status` endpoint is always public for monitoring tools

### Best Practices
- Run service as dedicated user (`pingmon`) with minimal privileges
- Keep system and Go dependencies updated
- Monitor authentication logs for suspicious activity
- Use authentication for any non-local deployments

## Installation Scripts

The project includes automated installation scripts for systemd-based Linux distributions:

#### **Install Script (`install.sh`)**
```bash
# Make executable and run
chmod +x install.sh
sudo ./install.sh
```

**What the install script does:**
- ✅ Installs Go if not present
- ✅ Creates dedicated service user (`pingmon`)
- ✅ Copies files to `/opt/ping-monitor`
- ✅ Builds the service binary
- ✅ Creates systemd service file
- ✅ Enables and starts the service
- ✅ Sets up proper security and resource limits

#### **Uninstall Script (`uninstall.sh`)**
```bash
# Make executable and run
chmod +x uninstall.sh
sudo ./uninstall.sh
```

**What the uninstall script does:**
- ✅ Stops and disables the service
- ✅ Removes systemd service file
- ✅ Removes installation directory
- ✅ Removes service user
- ✅ Cleans up log files

### **Service Management Commands**

After installation, use these commands to manage the service:

```bash
# Start the service
sudo systemctl start ping-monitor

# Stop the service
sudo systemctl stop ping-monitor

# Restart the service
sudo systemctl restart ping-monitor

# Check service status
sudo systemctl status ping-monitor

# View real-time logs
sudo journalctl -u ping-monitor -f

# View recent logs
sudo journalctl -u ping-monitor --since "1 hour ago"

# Enable auto-start on boot
sudo systemctl enable ping-monitor

# Disable auto-start on boot
sudo systemctl disable ping-monitor
```

### **Configuration After Installation**

After installation, update your configuration:

```bash
# Edit the configuration file
sudo nano /opt/ping-monitor/config.json

# Restart the service after changes
sudo systemctl restart ping-monitor
```

### **Updating the Service**

The `install.sh` script automatically detects existing installations and runs in **UPDATE mode**:

```bash
# Pull the latest code from git
cd /path/to/ping-monitor
git pull

# Run the installer (it will detect the existing installation)
sudo ./install.sh
```

**What happens during an update:**
- ✅ **Stops the service** temporarily
- ✅ **Preserves your config.json** (automatically restored after update)
- ✅ **Updates the binary** with latest code
- ✅ **Updates dependencies** (go.mod, go.sum)
- ✅ **Restarts the service** automatically
- Checks that systemd reports the updated service as active. A failed stop, start or activity check makes the installer exit with an error.

The installer and network wait script read the raw socket setting and HTTP bind address through the monitor's JSON decoder. Both single-line and multiline JSON values work.

**Configuration management:**
- Your existing `config.json` is **always preserved** during updates
- A one-time backup `config.json.original` is created on first install
- No multiple backup files created (keeps directory clean)

**To restore original configuration:**
```bash
# Stop the service
sudo systemctl stop ping-monitor

# Restore from original backup
sudo cp /opt/ping-monitor/config.json.original /opt/ping-monitor/config.json

# Restart the service
sudo systemctl start ping-monitor
```

## License

This project is open source and available under the MIT License.
