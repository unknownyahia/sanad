#!/bin/sh
# All that the key of the backup process can do on the recovery store. It works like the script of
# the merge service's key: sshd starts it for every connection with that key, and the key's line
# in authorized_keys names the only folder that it reaches:
#
#   restrict,command="/bin/sh .ssh/sanad-backup-gate.sh 'STORE'" ssh-ed25519 ...
#
# These are all requests. Nobody can read a copy with this key, replace one, or choose one to be
# deleted. So whoever takes over this computer cannot take the copies away as well.
#
#   backup-list 'STORE/backups'               names the copies, with their size in bytes
#   backup-add 'STORE/backups' NAME SHA256    reads a new copy
#   backup-tidy 'STORE/backups'               deletes what the rule below no longer needs
#   backup-room 'STORE/backups'               tells how many KB are free there
#
# A copy has one of these names. SYSTEM is the number that PostgreSQL gives to every new database,
# because each of them begins to count its log files from the start.
#
#   log.SYSTEM.FILE.gz                        one finished file of the journal's log
#   base.SYSTEM.TIME.FILE.tar.gz              the whole database, which needs the log from FILE on
#   forge.TIME.tar.gz                         the whole forge
set -eu
umask 077
export LC_ALL=C PATH=/usr/bin:/bin:/usr/sbin:/sbin
backups=$1/backups
request=${SSH_ORIGINAL_COMMAND-}

refuse() {
  echo "The recovery store: this key cannot do that." >&2
  exit 1
}

is_name() {
  case $1 in *[!A-Za-z0-9.]*) return 1 ;; esac # no space, no slash and no second line
  file='[0-9A-F]{24}' time='[0-9]{8}T[0-9]{6}Z'
  echo "$1" | grep -Eqx "log\.[0-9]{1,20}\.($file|[0-9A-F]{8}\.history)\.gz|base\.[0-9]{1,20}\.$time\.$file\.tar\.gz|forge\.$time\.tar\.gz"
}
sha256() {
  if command -v sha256sum >/dev/null; then sha256sum; else shasum -a 256; fi | cut -c1-64
}

add() { # NAME SHA256
  cd "$backups"
  mkdir -p incoming
  find incoming -type f -mmin +1440 -exec rm -f {} + # what an interrupted copy has left behind
  part=$(mktemp "$PWD/incoming/XXXXXXXX")
  cat >"$part"
  if [ "$(sha256 <"$part")" != "$2" ]; then
    echo "The recovery store: $1 has not arrived as it was sent." >&2
    exit 1
  fi
  sync
  # A name can be taken only once. The same content again is fine, because an answer can get lost.
  if ! ln "$part" "$1" 2>/dev/null && ! cmp -s "$part" "$1"; then
    echo "The recovery store: there is another $1." >&2
    exit 1
  fi
}

# Every copy stays for seven days, and the newest two of each kind stay however old they are. A log
# file stays as long as the oldest database copy needs it. The age is the one that this computer
# has noted, whatever the name says.
tidy() {
  cd "$backups"
  for kind in base forge; do
    ls -t | grep "^$kind\." | tail -n +3 | while read -r name; do
      find "$name" -mmin +10080 -exec rm -f {} \;
    done
  done
  # The place in the log is the name without the number of the timeline, which grows with a restore.
  {
    ls | grep '^base\.' || true
    echo logs
    find . -maxdepth 1 -name 'log.*' -mmin +10080 | sed 's|^\./||'
  } | awk -F. '
    $0 == "logs" {logs = 1; next}
    !logs {place = substr($4, 9); if (!($2 in first) || place < first[$2]) first[$2] = place; next}
    length($3) == 24 && (!($2 in first) || substr($3, 9) < first[$2])' |
    while read -r name; do rm -f "$name"; done
}

part=
trap '[ -z "$part" ] || rm -f "$part"' EXIT
trap 'exit 1' HUP INT TERM

# Without this, a disk that is not there would look like a store without any copies.
if [ ! -d "$1" ]; then
  echo "The recovery store: there is no folder $1." >&2
  exit 1
fi

case $request in
"backup-list '$backups'")
  if [ -d "$backups" ]; then ls -ln "$backups" | awk '$1 ~ /^-/ {print $NF, $5}'; fi
  ;;
"backup-add '$backups' "*)
  words=${request#"backup-add '$backups' "}
  name=${words%% *} digest=${words#* }
  is_name "$name" || refuse
  case $digest in *[!0-9a-f]*) refuse ;; esac
  [ ${#digest} -eq 64 ] || refuse
  mkdir -p "$backups"
  add "$name" "$digest"
  ;;
"backup-tidy '$backups'")
  if [ -d "$backups" ]; then tidy; fi
  ;;
"backup-room '$backups'")
  df -Pk "$1" | awk 'NR == 2 {print $4}'
  ;;
*) refuse ;;
esac
