# Linux Build Node Setup Runbook (Android-Only Builds)

**Applies to:** WP-190 · Dev Plan §20.20 · Master Plan Part 20 C15 (`nodes`)

A Linux build node offloads Android Gradle compile, unit-test, and APK/AAB assembly jobs from the
Mac mini hub. It is deliberately scoped to **Android command-line builds without an emulator** and
**never holds signing secrets** (`trusted_signing` is disallowed on Linux with
`signing_not_allowed_here` / `linux_node_no_signing`).

---

## 1. Hardware and OS Requirements

- **OS:** Ubuntu 24.04 LTS (x86_64 / `amd64` or Arm64 / `arm64`, systemd-based)
- **Memory:** 8 GB minimum for Gradle builds (16 GB recommended for multi-module Android apps)
- **Disk:** At least **60 GB free** on the work volume (the node refuses new jobs at ≥ 85% disk used,
  and the hub raises `node_unhealthy` below 15% free space)
- **Network:** Always-on tailnet connectivity to the Guild Hall hub on TCP `:8483` with Tailscale
  tag `tag:guild-node`
- **No emulator required:** KVM and Android emulator system images are not needed for Android-only
  Gradle build nodes

---

## 2. Create the Dedicated `guildnode` User and Folders

Builds never run as `root` or as a developer's interactive account.

```bash
sudo useradd --create-home --shell /usr/sbin/nologin guildnode
sudo -u guildnode mkdir -p /home/guildnode/GuildNode/{bin,jobs,cache,run/logs,certs}
sudo chmod 700 /home/guildnode/GuildNode/certs
```

---

## 3. Install Prerequisites (JDK 21, Android SDK Command-Line Tools, Git, Tailscale)

### 3.1 System packages and Temurin JDK 21

```bash
sudo apt-get update
sudo apt-get install -y ca-certificates curl git unzip gnupg apt-transport-https

# Adoptium Temurin JDK 21
curl -fsSL https://packages.adoptium.net/artifactory/api/gpg/key/public \
  | sudo gpg --dearmor -o /usr/share/keyrings/adoptium.gpg
echo "deb [signed-by=/usr/share/keyrings/adoptium.gpg] https://packages.adoptium.net/artifactory/deb $(. /etc/os-release && echo "$VERSION_CODENAME") main" \
  | sudo tee /etc/apt/sources.list.d/adoptium.list >/dev/null
sudo apt-get update
sudo apt-get install -y temurin-21-jdk

java -version
```

### 3.2 Android SDK Command-Line Tools (No Emulator)

Install only the command-line tools, platform-tools, pinned Android platform API, and build-tools
matching `ops/toolchains.lock.yaml`:

```bash
sudo mkdir -p /opt/android-sdk/cmdline-tools
cd /tmp
curl -fsSLO https://dl.google.com/android/repository/commandlinetools-linux-11076708_latest.zip
sudo unzip -q commandlinetools-linux-11076708_latest.zip -d /opt/android-sdk/cmdline-tools
sudo mv /opt/android-sdk/cmdline-tools/cmdline-tools /opt/android-sdk/cmdline-tools/latest

export ANDROID_HOME=/opt/android-sdk
export PATH="$ANDROID_HOME/cmdline-tools/latest/bin:$ANDROID_HOME/platform-tools:$PATH"

yes | sudo -E "$ANDROID_HOME/cmdline-tools/latest/bin/sdkmanager" --licenses >/dev/null
sudo -E "$ANDROID_HOME/cmdline-tools/latest/bin/sdkmanager" \
  "platform-tools" \
  "platforms;android-36" \
  "build-tools;36.0.0"

sudo chown -R root:guildnode /opt/android-sdk
sudo chmod -R g+rX /opt/android-sdk
```

Verify installed SDK packages:

```bash
"$ANDROID_HOME/cmdline-tools/latest/bin/sdkmanager" --list_installed
```

### 3.3 Tailscale, Time Sync, and Sleep Prevention

```bash
# Join the tailnet with the build-node ACL tag
sudo tailscale up --advertise-tags=tag:guild-node
tailscale status

# Keep NTP active (hub alerts on clock skew > 30 s)
sudo timedatectl set-ntp true

# Prevent host sleep/suspend
sudo systemctl mask sleep.target suspend.target hibernate.target hybrid-sleep.target
```

---

## 4. Enroll and Install the Systemd Unit

Open **P18 Admin › Hub and operations › Queue and nodes › Add node**, select **Linux (Android builds only)**,
choose your architecture (`amd64` or `arm64`), and copy the one-time enrollment token (valid for
30 minutes) and hub CA SPKI pin.

Run `ops/node/install-linux.sh` as root (or via `sudo`):

```bash
sudo ANDROID_HOME=/opt/android-sdk \
  JAVA_HOME=/usr/lib/jvm/temurin-21-jdk-amd64 \
  bash ops/node/install-linux.sh \
    --hub "https://guildhall.<tailnet>.ts.net:8483" \
    --token "<ONE_TIME_TOKEN>" \
    --pin "sha256:<HUB_CA_SPKI_SHA256>" \
    --name "Android Linux Builder"
```

The installer:
1. Verifies Git, JDK 21, Android SDK command-line tools, and Tailscale.
2. Downloads `guild-buildd` (`linux/amd64` or `linux/arm64`, `CGO_ENABLED=0` node-only build) and checks SHA-256.
3. Enrolls the node via pinned TLS 1.3 (`POST /node/v1/register`) and stores its ECDSA P-256 client key and certificate in `/home/guildnode/GuildNode/certs/` (`0700`/`0600`).
4. Writes `/etc/systemd/system/guildhall-node.service` (`User=guildnode`, `Restart=on-failure`, `RestartSec=10`, `Nice=5`, `NoNewPrivileges=true`) and runs `systemctl daemon-reload` + `systemctl enable --now guildhall-node.service`.

---

## 5. Verify Live Checks and Smoke Job

In the P18 add-node wizard, verify that all live checks turn green:
- **Registered & Connected:** mTLS WebSocket open on `:8483`
- **Toolchain report:** `os:linux`, `arch:amd64` (or `arm64`), `jdk:21`, `android-sdk:36`
- **Clock skew:** `≤ 2 s`
- **Disk free:** `≥ 60 GB` and `≥ 15%` free

Then run the smoke job (`./gradlew :core:model:assemble`) to enable the node for routed Android builds.

Inspect service health locally at any time:

```bash
sudo systemctl status guildhall-node.service
sudo journalctl -u guildhall-node.service -n 100 --no-pager
sudo -u guildnode /home/guildnode/GuildNode/bin/guild-buildd --node status --home /home/guildnode/GuildNode
```

---

## 6. Operations: Health Alerts, Drain/Enable, and Uninstall

### Node Health Alerts (routed to the on-duty person)
- **Offline > 5 min** with queued jobs pinned to this node → `node_offline` (`warning`, or `critical` when a `release`/`package`/P0 job waits)
- **Free disk < 15%** → `node_unhealthy` (`disk_low`; auto-resolves at ≥ 20% free)
- **Toolchain mismatch** vs `ops/toolchains.lock.yaml` → `node_unhealthy` (`toolchain_mismatch`)
- **3 consecutive failed jobs** → `node_unhealthy` (`repeated_failures`; resets on next passing job)

### Drain and Re-Enable
Use **P18 › Queue and nodes** (or mobile/H5 emergency actions with re-authentication) to **Drain**
a node before OS/SDK maintenance. Draining lets any in-flight job complete cleanly while refusing
all new offers; **Enable** resumes job offers immediately. Both transitions are audited (`node.drained`
/ `node.enabled`).

### Clean Uninstall

```bash
sudo bash ops/node/install-linux.sh --uninstall --home /home/guildnode/GuildNode
```
