#!/usr/bin/env bash
# One virtual machine around Docker, Guino and all its sandboxes, for a server
# that also runs other services. See docs/docs/walled-machine.md.
#
#   walled-machine.sh install <guino binary> [folder]   make or update it (as root)
#   <folder>/machine ssh [command]                      a shell, or one command, in it
#
# Settings are read from the environment at the first install and then kept in
# <folder>/settings: CPUS, MEMORY_GB, DISK_GB, KEEP_FREE_GB (space that has to
# stay free on the server), WRITE_MBPS, WRITE_IOPS, READ_MBPS, READ_IOPS, UPLOAD_MBPS, CID
# (number of its virtual socket), DENY (more addresses it must not reach).
set -euo pipefail
umask 022
unit="guino-machine"
fail() { printf '%s\n' "$*" >&2; exit 1; }
own_addresses() { ip -4 -o addr show | awk '{ split($4, a, "/"); print a[1] }' | sort -u; }
load() { # shellcheck disable=SC1090
  source "$1/settings"; }

install_machine() {
  [ "$(id -u)" = 0 ] || fail 'run this as root'
  local guino=${1:-} dir have name default saved
  have=$(sed -n 's|^ExecStop=\(.*\)/machine stop$|\1|p' "/etc/systemd/system/$unit.service" 2>/dev/null || true)
  dir=${2:-${have:-/var/lib/guino-machine}}
  [ "$dir" = "${have:-$dir}" ] || fail "the machine is already installed in $have"
  [ -x "$guino" ] || fail 'usage: walled-machine.sh install <guino binary> [folder]'
  # An older one does not know kept sandboxes and destroys them when it stops.
  grep -qa container_missing "$guino" || fail 'this Guino is too old: it has no kept sandboxes'
  [ "$(uname -m)" = x86_64 ] || fail 'only x86_64 servers are supported'
  [ -e /dev/kvm ] || fail 'this server has no KVM'
  case "$dir" in
    /home/* | /root/*) fail 'choose a folder outside /home and /root' ;;
    *[!a-zA-Z0-9/._-]* | [!/]*) fail 'the folder has to be a full path of plain characters' ;;
  esac
  for name in qemu-system-x86_64 qemu-img socat python3 curl ssh ip ss nft; do
    command -v "$name" >/dev/null || fail "$name is missing. On Ubuntu and Debian: apt-get install qemu-system-x86 qemu-utils socat python3 curl openssh-client iproute2 nftables"
  done
  mkdir -p "$dir/seed"
  # Root runs what is in this folder.
  [ -z "$(find "$dir" -maxdepth 0 \( ! -uid 0 -o -perm /022 \))" ] || fail "only root may own and change $dir"
  modprobe vhost_vsock

  touch "$dir/settings"
  for name in CPUS=4 MEMORY_GB=8 DISK_GB=60 KEEP_FREE_GB=50 WRITE_MBPS=50 WRITE_IOPS=500 READ_MBPS=100 READ_IOPS=1000 UPLOAD_MBPS=20 CID=42 DENY=; do
    default=${name#*=} name=${name%%=*}
    saved=$(sed -n "s/^$name='\(.*\)'\$/\1/p" "$dir/settings")
    declare -g "$name=${!name-${saved:-$default}}"
    case "$name=${!name}" in DENY=*[!0-9./\ ]*) fail 'DENY takes IPv4 addresses and ranges' ;; DENY=*) ;;
      *=*[!0-9]* | *= | *=0) fail "$name has to be a number" ;; esac
    printf "%s='%s'\n" "$name" "${!name}"
  done > "$dir/settings.new"
  printf "SOCAT='%s'\n" "$(command -v socat)" >> "$dir/settings.new"
  mv "$dir/settings.new" "$dir/settings"

  systemctl is-active -q "$unit" || [ $(($(awk '/^MemAvailable/ { print $2 }' /proc/meminfo) >> 20)) -ge $((MEMORY_GB + 2)) ] ||
    fail "the server has too little free memory for a machine of $MEMORY_GB GB (MEMORY_GB)"

  id "$unit" >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin "$unit"
  [ -f "$dir/key" ] || ssh-keygen -q -t ed25519 -N '' -C "$unit" -f "$dir/key"
  make_disk "$dir"
  cat > "$dir/seed/user-data" <<EOF
#cloud-config
users: [{name: guino, sudo: "ALL=(ALL) NOPASSWD:ALL", shell: /bin/bash, ssh_authorized_keys: ["$(cat "$dir/key.pub")"]}]
write_files:
  - {path: /etc/systemd/resolved.conf.d/dns.conf, content: "[Resolve]\nDNS=1.1.1.1 8.8.8.8\nDomains=~.\n"}
  - {path: /etc/systemd/system/way-in.socket, content: "[Socket]\nListenStream=vsock::22\nAccept=yes\n[Install]\nWantedBy=sockets.target\n"}
  - {path: /etc/systemd/system/way-in@.service, content: "[Service]\nRuntimeDirectory=sshd\nRuntimeDirectoryPreserve=yes\nExecStart=-/usr/sbin/sshd -i\nStandardInput=socket\n"}
runcmd: [systemctl daemon-reload, systemctl restart systemd-resolved, systemctl enable --now way-in.socket]
EOF
  echo "instance-id: $unit" > "$dir/seed/meta-data"
  install -m 755 "$0" "$dir/machine.new" && mv "$dir/machine.new" "$dir/machine"
  write_unit "$dir" > "$dir/unit.new"
  if ! cmp -s "$dir/unit.new" "/etc/systemd/system/$unit.service"; then
    cp "$dir/unit.new" "/etc/systemd/system/$unit.service"
    systemctl daemon-reload
    if systemctl is-active -q "$unit"; then
      echo "The settings of the machine changed. They apply after: systemctl restart $unit (this ends what runs in it)"
    fi
  fi
  rm "$dir/unit.new"
  # Adds an address to the wall as soon as the server gets it.
  cat > "/etc/systemd/system/$unit-wall.service" <<EOF
[Unit]
Description=Keeps new addresses of the server behind the wall of $unit
BindsTo=$unit.service
After=$unit.service
StartLimitIntervalSec=0
[Service]
ExecStart=$dir/machine watch
Restart=always
RestartSec=1
[Install]
WantedBy=$unit.service
EOF
  systemctl daemon-reload
  systemctl enable -q "$unit" "$unit-wall"
  { systemctl start "$unit" && systemctl restart "$unit-wall"; } || { journalctl -u "$unit" -n 5 --no-pager -o cat >&2; fail 'the machine did not start'; }

  echo 'Waiting for the machine'
  for _ in $(seq 60); do
    "$dir/machine" ssh true 2>/dev/null && break
    sleep 2
  done
  "$dir/machine" ssh true || { "$dir/machine" console >&2; fail 'the machine does not answer'; }
  "$dir/machine" ssh 'cat > /tmp/guino.new' < "$guino"
  "$dir/machine" ssh 'sudo bash -s' < <(declare -f setup_inside; echo setup_inside)
  echo "Ready. A shell in it: $dir/machine ssh"
}

# The disk is written in full, so that it cannot run into a full server later,
# and it is never made again where one exists.
make_disk() {
  local dir=$1 free image=https://cloud-images.ubuntu.com/noble/current
  if [ -f "$dir/disk.raw" ]; then
    [ "$(stat -c %s "$dir/disk.raw")" = $((DISK_GB << 30)) ] || echo 'The disk keeps the size it was made with'
    return
  fi
  free=$(($(df --output=avail -B1 "$dir" | tail -1) >> 30))
  [ "$free" -ge $((DISK_GB + KEEP_FREE_GB)) ] ||
    fail "$free GB are free, but the disk takes $DISK_GB GB and $KEEP_FREE_GB GB have to stay free (DISK_GB, KEEP_FREE_GB)"
  [ -f "$dir/image" ] || curl -fsSL -o "$dir/image" "$image/noble-server-cloudimg-amd64.img"
  curl -fsSL "$image/SHA256SUMS" | awk -v f="$dir/image" '$2 == "*noble-server-cloudimg-amd64.img" { print $1 "  " f }' |
    sha256sum -c --quiet || { rm -f "$dir/image"; fail 'the system image is not the published one, try again'; }
  # Slowly and past the cache, so that the live services do not wait for it.
  nice -n 19 qemu-img convert -O raw -r 100M -t none "$dir/image" "$dir/disk.new"
  fallocate -l "${DISK_GB}G" "$dir/disk.new" || fail 'this file system cannot reserve the space of the disk'
  chown "$unit:" "$dir/disk.new" && chmod 600 "$dir/disk.new"
  mv "$dir/disk.new" "$dir/disk.raw"
  rm "$dir/image"
}

write_unit() {
  local dir=$1
  cat <<EOF
[Unit]
Description=Virtual machine around Guino and its sandboxes
Wants=network-online.target
After=network-online.target
StartLimitIntervalSec=0

[Service]
User=$unit
SupplementaryGroups=kvm
RuntimeDirectory=$unit
RuntimeDirectoryMode=0700
# The wall: nothing of this server, no private network, no IPv6. The addresses
# of the server itself are added at each start, and a probe checks the filter.
IPAddressDeny=127.0.0.0/8 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 169.254.0.0/16 100.64.0.0/10 224.0.0.0/4 ::/0
ExecStartPre=+$dir/machine deny
ExecStartPre=$dir/machine probe
ExecStart=$(command -v qemu-system-x86_64) -name $unit -accel kvm -cpu host -smp $CPUS -m ${MEMORY_GB}G -display none \\
  -chardev ringbuf,id=console,size=65536 -serial chardev:console -monitor unix:/run/$unit/monitor,server=on,wait=off \\
  -drive file=$dir/disk.raw,format=raw,if=none,id=disk,cache=none,aio=native,throttling.bps-write=$((WRITE_MBPS * 1000000)),throttling.iops-write=$WRITE_IOPS,throttling.bps-read=$((READ_MBPS * 1000000)),throttling.iops-read=$READ_IOPS \\
  -device virtio-blk-pci,drive=disk,bootindex=1 \\
  -blockdev driver=vvfat,node-name=seed,dir=$dir/seed,label=cidata,read-only=on -device virtio-blk-pci,drive=seed \\
  -netdev user,id=net,ipv6=off -device virtio-net-pci,netdev=net -device vhost-vsock-pci,guest-cid=$CID
ExecStop=$dir/machine stop
TimeoutStopSec=120
Restart=always
RestartSec=15
# The live services come first. The limit of the unit is above the memory of the
# machine, or the kernel would end the whole machine instead of a process in it.
CPUQuota=$((CPUS * 100))%
CPUWeight=20
IOWeight=20
MemoryMax=$((MEMORY_GB + 1))G
MemorySwapMax=0
OOMScoreAdjust=500
TasksMax=256
NoNewPrivileges=yes
CapabilityBoundingSet=
DevicePolicy=closed
DeviceAllow=/dev/kvm rw
DeviceAllow=/dev/vhost-vsock rw
ProtectSystem=strict
ReadWritePaths=$dir/disk.raw
ProtectHome=yes
PrivateTmp=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictNamespaces=yes
RestrictAddressFamilies=AF_INET AF_UNIX AF_NETLINK

[Install]
WantedBy=multi-user.target
EOF
}

# Runs as root in the machine, from the install.
setup_inside() {
  set -euo pipefail
  export DEBIAN_FRONTEND=noninteractive
  cloud-init status --wait >/dev/null || true
  # What does not stop by itself must not hold up a shutdown of the machine.
  mkdir -p /etc/systemd/system.conf.d
  printf '[Manager]\nDefaultTimeoutStopSec=20s\n' > /etc/systemd/system.conf.d/stop.conf
  systemctl daemon-reexec
  if [ "$(dpkg-query -W -f '${db:Status-Status}' docker.io 2>/dev/null)" != installed ]; then
    # Containers go on while an update restarts Docker. All together they leave
    # memory for Docker and Guino, which otherwise stop answering.
    printf '[Slice]\nMemoryMax=80%%\n' > /etc/systemd/system/sandboxes.slice
    mkdir -p /etc/docker && echo '{"live-restore": true, "cgroup-parent": "sandboxes.slice"}' > /etc/docker/daemon.json
    dpkg --configure -a && apt-get update -qq && apt-get install -y -qq docker.io >/dev/null
  fi
  mkdir -p /etc/guino /var/lib/guino && chmod 700 /etc/guino /var/lib/guino
  # All callers come from one address, so the limit per address is high.
  [ -f /etc/guino/config.yaml ] || (umask 077; cat > /etc/guino/config.yaml) <<EOF
server: {host: 127.0.0.1, port: 8080, rate_limit_rps: 200, rate_limit_burst: 400}
auth: {enabled: true, api_keys: ["$(openssl rand -hex 24)"]}
store: {path: /var/lib/guino/guino.db}
runtime: {network_id: computers, default_network_mode: bridge, allow_unsafe_bridge: true, egress_profile: desktop}
sandbox: {default_pid_limit: 4096, default_cpu: 0, default_memory: $(($(awk '/^MemTotal/ { print $2 }' /proc/meminfo) * 512)), default_tmpfs: []}
EOF
  cat > /etc/systemd/system/guino.service <<'EOF'
[Unit]
Description=Guino
Wants=docker.service
After=docker.service
[Service]
ExecStart=/usr/local/bin/guino serve --config /etc/guino/config.yaml
Restart=always
RestartSec=2
OOMScoreAdjust=-900
[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  healthy() { for _ in $(seq 60); do curl -fsS -m 2 -o /dev/null http://127.0.0.1:8080/api/v1/health 2>/dev/null && return; sleep 0.5; done; return 1; }
  if ! cmp -s /tmp/guino.new /usr/local/bin/guino; then
    # All that needs space on a disk that may be full comes before the switch.
    install -m 755 /tmp/guino.new /usr/local/bin/guino.next
    if [ -f /usr/local/bin/guino ]; then
      systemctl stop guino
      cp /var/lib/guino/guino.db /var/lib/guino/guino.db.before ||
        { rm -f /var/lib/guino/guino.db.before; systemctl start guino; return 1; }
      mv /usr/local/bin/guino /usr/local/bin/guino.before
    fi
    mv /usr/local/bin/guino.next /usr/local/bin/guino
    systemctl enable -q guino
    if ! { systemctl start guino && healthy; }; then
      journalctl -u guino -n 5 --no-pager -o cat >&2
      if [ -f /usr/local/bin/guino.before ]; then
        systemctl stop guino
        systemctl reset-failed guino 2>/dev/null || true
        mv /usr/local/bin/guino.before /usr/local/bin/guino
        mv /var/lib/guino/guino.db.before /var/lib/guino/guino.db
        systemctl start guino
        healthy && echo 'The new Guino did not start, the one before is back' >&2
      fi
      return 1
    fi
  fi
  rm /tmp/guino.new
  systemctl enable -q --now guino && healthy && /usr/local/bin/guino version
}

# As root, before each start. The connections of the machine are connections of
# the server, whose table for them is shared with the live services. So a table
# of its own, which matches only the user of the machine, limits new ones.
limit_network() {
  load "$here"
  nft -f - <<EOF
table inet guino_machine
delete table inet guino_machine
table inet guino_machine {
  chain output {
    type filter hook output priority filter; policy accept;
    # The user in each rule: a packet without one belongs to the server.
    meta skuid "$unit" ct state new limit rate over 200/second burst 1000 packets drop
    meta skuid "$unit" limit rate over $UPLOAD_MBPS mbytes/second burst 2 mbytes drop
  }
}
EOF
}

deny_addresses() {
  local own
  load "$1"
  # An address allowed for all units of the server would win over the wall.
  [ -z "$(systemctl show -P IPAddressAllow -- -.slice system.slice "$unit.service" | tr -d '\n')" ] ||
    fail 'IPAddressAllow is set for the unit or a slice above it, which opens the wall'
  own=$(own_addresses)
  [ -n "$own" ] || fail 'cannot read the addresses of the server' # an empty list would take the wall down
  systemctl set-property --runtime "$unit" IPAddressDeny="${own//$'\n'/ } $DENY"
}

watch_addresses() {
  local now before=
  # Also every 30 seconds, in case a message was missed.
  while read -r -t 30 _ || [ $? -gt 128 ]; do
    now=$(own_addresses)
    [ "$now" = "$before" ] || deny_addresses "$here"
    before=$now
    # Another program may have emptied all tables.
    nft list table inet guino_machine >/dev/null 2>&1 || limit_network
  done < <(echo; exec ip -4 monitor address)
  fail 'the list of addresses ended'
}

# In the unit itself, so behind the same filter as the machine. A closed port
# answers "refused" when the filter does not work, so nothing has to listen.
probe() {
  local listeners
  # A listener here could be reached from the machine, and no filter sees it.
  listeners=$(ss -H -l --vsock 2>&1)
  [ -z "$listeners" ] || fail 'a program on this server listens on a virtual socket, which the machine could reach'
  # shellcheck disable=SC2046
  python3 - 127.0.0.1 $(own_addresses) <<'EOF'
import concurrent.futures, errno, socket, sys
def reached(address):
    with socket.socket() as s:
        s.settimeout(1)
        return s.connect_ex((address, 1)) in (0, errno.ECONNREFUSED)
with concurrent.futures.ThreadPoolExecutor(64) as pool:
    open_ = [a for a, r in zip(sys.argv[1:], pool.map(reached, sys.argv[1:])) if r]
if open_:
    sys.exit("the filter does not work, the machine could reach: " + " ".join(open_))
EOF
}

monitor() { load "$1" && echo "$2" | "$SOCAT" - "UNIX-CONNECT:/run/$unit/monitor"; }

here=$(dirname "$(readlink -f "$0")")
case "${1:-}" in
  install) install_machine "${@:2}" ;;
  deny)
    modprobe vsock_diag # without it the probe cannot list the listeners
    limit_network
    deny_addresses "$here" ;;
  watch) watch_addresses ;;
  probe) probe ;;
  console) monitor "$here" 'ringbuf_read console 65536' | cat -v ;;
  stop) # in order, as with the power button; systemd ends it after its timeout
    [ -n "${MAINPID:-}" ] || exit 0
    monitor "$here" system_powerdown >/dev/null
    while kill -0 "$MAINPID" 2>/dev/null; do sleep 0.5; done ;;
  ssh)
    load "$here"
    # Without the settings of the caller: a forwarded agent or port is a way out.
    exec ssh -F /dev/null -q -i "$here/key" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=5 -o HostKeyAlias="$unit" \
      -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile="$here/known_hosts" \
      -o ProxyCommand="$SOCAT - VSOCK-CONNECT:$CID:22" "guino@$unit" "${@:2}" ;;
  *) fail 'usage: walled-machine.sh install <guino binary> [folder] | ssh [command] | console' ;;
esac
