#!/usr/bin/env bash
# Prepares Ubuntu for the lab: the tools, two kernel limits, the network modules and,
# inside Windows, the clock and the memory that Linux may use. Running it again is safe.
#
#   bash setup.sh            install what is missing
#   bash setup.sh --check    change nothing, only check (the same as `make doctor`)
#
# Written for Ubuntu 24.04 in WSL 2. It asks for your Ubuntu password.
# shellcheck disable=SC1091,SC2016,SC2086
set -euo pipefail

GO=1.27.5
KUBECTL=1.37.4
KIND=0.33.0
COSIGN=3.1.7

# Kubernetes and Calico use these. The kernel in WSL 2 has them, but as separate modules.
MODULES="br_netfilter ip_set ip_set_hash_ip ip_set_hash_net ipt_REJECT ipt_rpfilter nf_conntrack_netlink nft_compat
  xt_addrtype xt_comment xt_conntrack xt_CT xt_mark xt_MASQUERADE xt_multiport xt_nat xt_NFLOG xt_set xt_statistic"

# 11 of 16 GB for Linux. Without the last line, Windows stops Ubuntu 15 seconds after its
# last window closes, together with the lab.
WSLCONFIG="[wsl2]
memory=11GB
processors=8
swap=8GB

[general]
instanceIdleTimeout=-1"

# Windows sets the clock of WSL. Ubuntu's own time service corrects the same clock, and
# together they made it run 8% too fast and jump back twice a minute.
# https://github.com/microsoft/WSL/issues/42426
time_service_is_off() {
  ! systemctl -q is-enabled systemd-timesyncd 2>/dev/null && ! systemctl -q is-active systemd-timesyncd 2>/dev/null
}

cd "$(dirname "${BASH_SOURCE[0]}")"
if [ "$(uname -s)" != Linux ]; then
  echo "The lab runs on Ubuntu, for example inside Windows. See docs/development.md."
  exit 1
fi
if uname -r | grep -qi microsoft; then WSL=yes; else WSL=no; fi

# --- install --------------------------------------------------------------------

say() { printf '\n%s\n' "$1"; }

version() { # The first version number that a command prints, or nothing.
  { "$@" 2>/dev/null || true; } | grep -oE '[0-9]+\.[0-9]+(\.[0-9]+)?' | sed -n 1p || true
}

apt_install() { sudo env DEBIAN_FRONTEND=noninteractive apt-get install -y -q "$@"; }

download() { # address, file, checksum command, expected checksum
  curl -fL --retry 3 --progress-bar -o "$2" "$1"
  echo "$4  $2" | "$3" --check --quiet || { echo "The checksum of $1 is wrong. Nothing was installed from it."; exit 1; }
}

install_docker() { # The steps from https://docs.docker.com/engine/install/ubuntu/
  sudo install -m 0755 -d /etc/apt/keyrings
  sudo curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
  sudo chmod a+r /etc/apt/keyrings/docker.asc
  printf '%s\n' "Types: deb" "URIs: https://download.docker.com/linux/ubuntu" \
    "Suites: $(. /etc/os-release && echo "$VERSION_CODENAME")" "Components: stable" \
    "Architectures: $ARCH" "Signed-By: /etc/apt/keyrings/docker.asc" |
    sudo tee /etc/apt/sources.list.d/docker.sources >/dev/null
  sudo apt-get update -q
  apt_install docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
}

install_go() {
  local sum=174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91
  [ "$ARCH" = amd64 ] || sum=6646f0fca41f88090aef3ebbfc2b93a80b33c329f16f8a140302809eea0ebbdb
  download "https://go.dev/dl/go$GO.linux-$ARCH.tar.gz" "$TMP/go.tgz" sha256sum "$sum"
  sudo rm -rf /usr/local/go
  sudo tar -C /usr/local -xzf "$TMP/go.tgz"
  sudo ln -sf /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/
  hash -r
}

install_kubectl() {
  local sum=e6366e529cdb10d41f89edd1745ecb0cd0c05ccbb8c4b37ddc192d51c5faf1e0f0b27cf7a6fe868b53c2e6b0fca86a714c233d604b2b2852bfcdacca0a60b32f
  [ "$ARCH" = amd64 ] || sum=9c1b2138e0951d82d96221d7377b8e49055ec83e0bd7f0a4d7c61adc9a76483a37d0badd9701f1a9290e5255e01a65db901aed49cf1a1daafd91a45eac9df9a5
  download "https://dl.k8s.io/v$KUBECTL/kubernetes-client-linux-$ARCH.tar.gz" "$TMP/kubectl.tgz" sha512sum "$sum"
  tar -C "$TMP" -xzf "$TMP/kubectl.tgz" kubernetes/client/bin/kubectl
  sudo install -m 0755 "$TMP/kubernetes/client/bin/kubectl" /usr/local/bin/kubectl
}

install_with_go() { # command, version, package. Go checks the source against its public checksum log.
  GOBIN="$TMP/bin" CGO_ENABLED=0 go install -p 6 "$3@v$2"
  sudo install -m 0755 "$TMP/bin/$1" "/usr/local/bin/$1"
}

give_linux_memory() {
  local home file
  home=$(powershell.exe -NoProfile -NonInteractive -Command '$env:USERPROFILE' 2>/dev/null | tr -d '\r' || true)
  file=${home:+$(wslpath "$home")/.wslconfig}
  if [ -n "$file" ] && grep -qs '^memory=' "$file"; then
    echo "$home\\.wslconfig already sets the memory, so it stays as it is."
  elif [ -n "$file" ] && [ ! -e "$file" ] && printf '%s\n' "$WSLCONFIG" 2>/dev/null >"$file"; then
    echo "Written to $home\\.wslconfig"
  else
    printf 'Put these lines into the file .wslconfig in your Windows user folder:\n\n%s\n' "$WSLCONFIG"
  fi
}

install_all() {
  [ "$(id -u)" != 0 ] || { echo "Run this as your normal Ubuntu user, without sudo."; exit 1; }
  ARCH=$(dpkg --print-architecture)
  case $ARCH in amd64 | arm64) ;; *) echo "No downloads for the processor type $ARCH."; exit 1 ;; esac
  TMP=$(mktemp -d)
  trap 'rm -rf "$TMP"' EXIT

  say "Ubuntu packages"
  sudo apt-get update -q
  apt_install build-essential ca-certificates curl gh git jq kmod make openssh-client perl procps python3-venv
  docker --version >/dev/null 2>&1 || { say "Docker"; install_docker; }
  id -nG "$(id -un)" | grep -qw docker || sudo usermod -aG docker "$(id -un)"
  [ "$(version go version)" = "$GO" ] || { say "Go $GO"; install_go; }
  [ "$(version kubectl version --client)" = "$KUBECTL" ] || { say "kubectl $KUBECTL"; install_kubectl; }
  [ "$(version kind version)" = "$KIND" ] || { say "kind $KIND"; install_with_go kind "$KIND" sigs.k8s.io/kind; }
  [ "$(version cosign version)" = "$COSIGN" ] ||
    { say "cosign $COSIGN (a few minutes)"; install_with_go cosign "$COSIGN" github.com/sigstore/cosign/v3/cmd/cosign; }

  say "Kernel limits and modules"
  printf 'fs.inotify.max_user_watches = 524288\nfs.inotify.max_user_instances = 512\n' |
    sudo tee /etc/sysctl.d/99-sanad.conf >/dev/null
  sudo sysctl -q -p /etc/sysctl.d/99-sanad.conf
  printf '%s\n' $MODULES | sudo tee /etc/modules-load.d/sanad.conf >/dev/null
  sudo modprobe -a $MODULES || true # the check below names the ones that are missing

  if [ "$WSL" = yes ]; then
    say "Clock"
    if time_service_is_off; then echo "Only Windows sets it, so nothing changes."; else
      sudo systemctl disable --now systemd-timesyncd || true # the check below names it
    fi
    say "Memory for Linux"
    give_linux_memory
    say "Installed. Now restart Linux so that every setting applies:"
    echo "  1. Close this window."
    echo "  2. In PowerShell, run: wsl --shutdown"
    echo "  3. Open Ubuntu again, go back to this folder, and run: make doctor"
  else
    say "Installed. Log out and in again, then run: make doctor"
  fi
}

# --- check ----------------------------------------------------------------------

PROBLEMS=0
ok() { printf '  ok   %s\n' "$1"; }
fix() { # what is wrong, what to do
  printf '  FIX  %s\n       %s\n' "$1" "$2"
  PROBLEMS=$((PROBLEMS + 1))
}

at_least() { [ "$(printf '%s\n%s\n' "$1" "$2" | sort -V | sed -n 1p)" = "$1" ]; } # wanted, found

check_all() {
  local restart="Log out and in again." update="Update the kernel." disk=/ gb m missing="" found name want
  if [ "$WSL" = yes ]; then
    restart="Close Ubuntu, run 'wsl --shutdown' in PowerShell, and open Ubuntu again."
    update="In PowerShell, run 'wsl --update' and then 'wsl --shutdown'. Open Ubuntu again."
    disk=/mnt/c
  fi

  case $PWD in
    /mnt/[a-z]/*) fix "the project is on the Windows drive, where it is slow" "Clone it again into your Ubuntu home folder." ;;
    *) ok "project folder" ;;
  esac

  gb=$(awk '/^MemTotal:/ {printf "%.1f", $2 / 1048576}' /proc/meminfo)
  if [ "${gb%.*}" -ge 10 ]; then ok "memory: $gb GB"; else
    fix "memory: $gb GB, and the lab needs 10" "Run 'bash setup.sh' if you have not. $restart"
  fi

  gb=$(df -Pk "$disk" 2>/dev/null | awk 'NR == 2 {print int($4 / 1048576)}' || true)
  gb=${gb:-0}
  if [ "$gb" -ge 20 ]; then ok "free disk space: $gb GB"; else
    fix "free disk space: $gb GB, and the lab needs 20 (50 before the first run)" "Delete large files that you no longer need."
  fi

  if [ "$(stat -fc %T /sys/fs/cgroup 2>/dev/null)" = cgroup2fs ]; then ok "cgroup v2"; else
    fix "Linux uses cgroup v1, and Kubernetes 1.37 does not start on it" "$update"
  fi

  if [ "$(cat /proc/sys/fs/inotify/max_user_instances)" -ge 512 ] && [ "$(cat /proc/sys/fs/inotify/max_user_watches)" -ge 524288 ]; then
    ok "file watch limits"
  else
    fix "the file watch limits are too low for four nodes" "Run 'bash setup.sh'."
  fi

  for m in $MODULES; do
    grep -qs "^$m " /proc/modules || grep -qs "/$m\.ko" "/lib/modules/$(uname -r)/modules.builtin" || missing="$missing $m"
  done
  if [ -z "$missing" ]; then ok "network modules"; else
    fix "network modules are not loaded:$missing" "Run 'bash setup.sh'. If they are still missing: $update"
  fi

  if [ "$WSL" = yes ] && [ ! -d /run/systemd/system ]; then
    fix "systemd is off, so Docker cannot start" "Put the lines '[boot]' and 'systemd=true' into /etc/wsl.conf. $restart"
  fi

  if [ "$WSL" = yes ]; then
    if time_service_is_off; then ok "clock: only Windows sets it"; else
      fix "clock: Ubuntu's time service and Windows both set it, which makes it run too fast" \
        "Run 'bash setup.sh', or only: sudo systemctl disable --now systemd-timesyncd"
    fi
  fi

  if found=$(docker info --format '{{.ServerVersion}}' 2>/dev/null) && [ -n "$found" ]; then ok "Docker $found"; else
    fix "Docker does not answer" "Run 'bash setup.sh' if you have not. $restart"
  fi

  while read -r name want found; do
    if [ "$found" = "$want" ]; then ok "$name $want"; else
      fix "$name is ${found:-missing}, and the lab uses $want" "Run 'bash setup.sh'."
    fi
  done <<EOF
Go $GO $(version go version)
kubectl $KUBECTL $(version kubectl version --client)
kind $KIND $(version kind version)
cosign $COSIGN $(version cosign version)
EOF

  while read -r name want found; do
    if [ -n "$found" ] && at_least "$want" "$found"; then ok "$name $found"; else
      fix "$name is ${found:-missing}, and the lab needs $want or newer" "Run 'bash setup.sh'."
    fi
  done <<EOF
Python 3.10 $(version python3 --version)
Git 2.38 $(version git --version)
EOF

  if [ "$PROBLEMS" = 0 ]; then echo "This computer is ready for the lab."; else
    echo "$PROBLEMS to fix. Then run 'make doctor' again."
    return 1
  fi
}

case ${1:-} in
  "") install_all ;;
  --check) check_all ;;
  *) sed -n '2,8s/^# \{0,1\}//p' "${BASH_SOURCE[0]##*/}"; exit 2 ;;
esac
