#!/bin/sh
# All that the platform's own key can do on the recovery store. There, sshd starts this script
# for every connection with that key, whatever the other side asks for, and passes the request
# on as a text. The key's line in authorized_keys names the only folder that it reaches:
#
#   restrict,command="/bin/sh .ssh/sanad-recovery-gate.sh 'STORE'" ssh-ed25519 ...
#
# This file is beside authorized_keys and not in the store, so the key cannot change it.
# `make platform` puts both there with the operator's key. These are all requests:
#
#   git-upload-pack 'STORE/ledger.git'          reads the ledger
#   git-receive-pack 'STORE/ledger.git'         adds records to the ledger
#   git-receive-pack 'STORE/mirrors/NAME.git'   adds to the copy of a tenant's repository
#   image-list 'STORE/images'                   names the images that have a complete copy
#   image-files 'STORE/images'                  reads names, and repeats those of good files
#   image-add 'STORE/images' DIGEST             reads a tar with an image's missing files
#
# A request is compared as a whole, and no part of it ever runs as a command. None of them
# creates a repository, and none can take back what is there.
set -eu
umask 077
export LC_ALL=C PATH=/usr/bin:/bin:/usr/sbin:/sbin
store=$1
request=${SSH_ORIGINAL_COMMAND-}

refuse() {
  echo "The recovery store: this key cannot do that." >&2
  exit 1
}

# Every repository has these rules in its own settings. They are repeated here, because one that
# somebody has restored by hand can lack them.
receive() { # REPOSITORY MORE SETTINGS
  repository=$1
  shift
  [ -d "$repository" ] || refuse
  git -c receive.denyNonFastForwards=true -c receive.denyDeletes=true \
    -c receive.hideRefs=refs -c 'receive.hideRefs=!refs/heads/main' "$@" receive-pack "$repository"
}

# Moving forward is not enough for the ledger, because its next commit could leave records out.
# So Git asks this before it takes a push.
write_ledger_rules() {
  cat <<'END'
#!/bin/sh
# A record can be added. Later, an approved image can be revoked, and a lifecycle can take its
# next step. Nothing else changes, and a new epoch is up to the recovery approver.
set -eu
state() { git cat-file blob "$1" | sed -n 's/^ "state": "\([a-z]*\)",*$/\1/p'; }
read -r old new ref
changes=$(git diff-tree -r --no-renames "$old" "$new")
printf '%s\n' "$changes" | while read -r _ mode before after how name; do
  if [ "$how" = M ]; then how=$(state "$before")-$(state "$after"); fi
  case $mode:$name:$how in
  100644:images/*.json:A | 100644:images/*.json:approved-revoked) ;;
  100644:lifecycles/*.json:A | 100644:lifecycles/*.json:active-retired | 100644:lifecycles/*.json:retired-archived) ;;
  100644:merges/*.json:A) ;;
  *)
    echo "The recovery store: the ledger cannot change like this: ${name:-no record}" >&2
    exit 1
    ;;
  esac
done
END
}

# A part of an image is named after the SHA-256 of its content.
is_digest() {
  case $1 in *[!0-9a-f]*) return 1 ;; esac
  [ ${#1} -eq 64 ]
}
sha256() {
  if command -v sha256sum >/dev/null; then sha256sum; else shasum -a 256; fi | cut -c1-64
}
is_good() { # FILE DIGEST
  [ -f "$1" ] && [ "$(sha256 <"$1")" = "$2" ]
}

# Only contents leave the archive, and this script gives them their names. So nothing in it can
# reach another place, neither with a path nor through a link.
add_image() { # DIGEST
  mkdir -p "$store/images/blobs/sha256" "$store/images/incoming"
  cd "$store/images"
  # What an interrupted copy has left behind.
  find incoming -mindepth 1 -maxdepth 1 -mmin +1440 -exec rm -rf {} +
  work=$(mktemp -d incoming/XXXXXXXX)
  cat >"$work/tar"
  tar -tf "$work/tar" >"$work/names"
  while read -r name; do
    [ "$name" = index.json ] || is_digest "$name" || refuse
    tar -xOf "$work/tar" "$name" >"$work/$name"
    if [ "$name" != index.json ] && ! is_good "$work/$name" "$name"; then
      echo "The recovery store: the content of $name has another digest." >&2
      exit 1
    fi
  done <"$work/names"
  [ -f "$work/index.json" ] || refuse
  while read -r name; do
    [ "$name" = index.json ] || mv "$work/$name" "blobs/sha256/$name"
  done <"$work/names"
  sync
  # The index comes last, so it stands for a complete copy. One that is there already stays.
  [ -f "$1.json" ] || ln "$work/index.json" "$1.json" || [ -f "$1.json" ]
}

work=
trap '[ -z "$work" ] || rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM

case $request in
"git-upload-pack '$store/ledger.git'")
  git upload-pack --strict "$store/ledger.git"
  ;;
"git-receive-pack '$store/ledger.git'")
  work=$(mktemp -d)
  write_ledger_rules >"$work/pre-receive"
  chmod u+x "$work/pre-receive"
  receive "$store/ledger.git" -c "core.hooksPath=$work"
  ;;
"git-receive-pack '$store/mirrors/"*".git'")
  name=${request#"git-receive-pack '$store/mirrors/"}
  name=${name%".git'"}
  case $name in "" | *[!a-z0-9-]*) refuse ;; esac
  receive "$store/mirrors/$name.git"
  ;;
"image-list '$store/images'")
  if [ -d "$store/images" ]; then find "$store/images" -maxdepth 1 -name '*.json'; fi
  ;;
"image-files '$store/images'")
  while read -r name; do
    digest=${name%.json}
    is_digest "$digest" || refuse
    if [ "$digest" != "$name" ]; then
      if [ -f "$store/images/$name" ]; then echo "$name"; fi
    # After a power cut, a part can be there and empty.
    elif is_good "$store/images/blobs/sha256/$name" "$name"; then
      echo "$name"
    fi
  done
  ;;
"image-add '$store/images' "*)
  digest=${request#"image-add '$store/images' "}
  is_digest "$digest" || refuse
  add_image "$digest"
  ;;
*) refuse ;;
esac
