# Runs on the recovery store with the operator's key, which has a shell there. It gives another
# key a line of its own in authorized_keys, and that line allows one script and nothing else. The
# caller sends the script, and sets folder, key, size, gate and mark. gate is the script's name.
set -eu
umask 077
cd "$HOME/.ssh"
cat >"$gate.new"
if [ "$(wc -c <"$gate.new")" -ne "$size" ]; then
  echo "$gate has not arrived completely" >&2
  exit 1
fi
if cmp -s "$gate.new" "$gate"; then
  rm "$gate.new"
else
  mv "$gate.new" "$gate"
  echo "the script .ssh/$gate"
fi

# Each store has one line for each kind of key, which ends with its mark.
line="restrict,command=\"/bin/sh .ssh/$gate '$folder'\" $key $mark"
ours() { awk -v mark="$mark" '$NF == mark' "$1"; }
others() { awk -v mark="$mark" '$NF != mark' "$1"; }
if [ "$(ours authorized_keys)" != "$line" ]; then
  { others authorized_keys && echo "$line"; } >authorized_keys.new
  # Everybody else has to get in as before, also when the disk is full.
  if [ "$(others authorized_keys.new)" != "$(others authorized_keys)" ] || [ "$(ours authorized_keys.new)" != "$line" ]; then
    echo "the new authorized_keys is not complete, so the old one stays" >&2
    exit 1
  fi
  mv authorized_keys.new authorized_keys
  echo "one line in .ssh/authorized_keys"
fi
