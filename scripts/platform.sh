#!/usr/bin/env bash
# Runs the platform beside the lab cluster until Ctrl-C: the API, the Git worker, the merge
# service, the status observer, the backups and the portal. `make platform` calls it, and prepares
# their stores first.
#
#   make platform RECOVERY_STORE=USER@HOST:FOLDER      # keeps the ledger on another computer
#
# Without RECOVERY_STORE the ledger is in lab/platform/recovery, which does not survive the
# loss of this computer. The first choice is kept in lab/platform/store. The logs are beside it,
# and the ones of the last two weeks are kept.
#
#   scripts/platform.sh revoke IMAGE REASON            # `make revoke` calls it
#   scripts/platform.sh backup                         # `make backup` calls it
#
# The operator does both while the platform runs, or while it does not.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
umask 077
context=kind-sanad bin=lab/bin work=$PWD/lab/platform secrets=lab/secrets
store=${RECOVERY_STORE:-$work/recovery}
mkdir -p "$work" "$secrets/cluster" "$secrets/prometheus"

# The database says itself where it puts the files of its log.
archive=$(docker inspect --format '{{range .Mounts}}{{if eq .Destination "/recovery"}}{{.Source}}{{end}}{{end}}' sanad-database)/wal
backups() { echo "-store=$store/backups" "-login=$secrets/backup" "-log=$archive" "-data=$work/backup"; }
if [ "${1:-}" = backup ]; then exec "$bin/backup" $(backups) -once; fi

kubectl config view --raw --minify --context "$context" -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d >"$work/cluster-ca.crt"
server=$(kubectl config view --minify --context "$context" -o jsonpath='{.clusters[0].cluster.server}')
# The processes read their token anew for every call, so it can be replaced while they run.
token() {
  kubectl --context "$context" create token "$1" -n platform-system --duration=24h >"$2.part"
  mv "$2.part" "$2"
}
tokens() {
  token merge-service "$secrets/cluster/merge-service"
  token status-observer "$secrets/cluster/status-observer"
  token monitoring "$secrets/prometheus/cluster-token"
}
tokens

journal() { echo "-database=postgres://sanad_$1@127.0.0.1:5432/platform" "-database-password-file=$secrets/journal/$1"; }
cluster() { echo "-kubernetes=$server" "-kubernetes-ca=$work/cluster-ca.crt" "-kubernetes-token-file=$secrets/cluster/$1"; }
at_forge() { echo "-forge=http://127.0.0.1:3000" "-token-file=$secrets/forge/$1.token" "-data=$work/${2:-$1}"; }
# TRUST comes from the Makefile: whose images are trusted, and the commit of the rules in the cluster.
# The key in -recovery-login counts only for a store on another computer.
recovery() { echo "-ledger=$store/ledger.git" "-mirrors=$store/mirrors" "-images=$store/images" "-recovery-login=$secrets/recovery" $TRUST; }

if [ "${1:-}" = revoke ]; then
  exec "$bin/merge-service" $(at_forge merge-service revoke) $(journal merge_service) $(cluster merge-service) $(recovery) "-revoke=$2" "-reason=$3"
fi

# The processes append to their logs, so a log can be cut while they run. A line that one of them
# writes between the copy and the cut is lost. The audit trail is in the journal, not here.
rotate() {
  for log in "$work"/*.log; do
    if [ -s "$log" ]; then gzip -c "$log" >"$log.$(date +%Y%m%d-%H%M%S).gz" && : >"$log"; fi
  done
  find "$work" -maxdepth 1 -name '*.log.*.gz' -mtime +14 -delete
}
rotate

stop() {
  trap - EXIT INT TERM
  kill $(jobs -p) 2>/dev/null || true
  wait || true
}
trap stop EXIT INT TERM
run() { "$bin/$1" "${@:2}" >>"$work/$1.log" 2>&1 & }
run platform-api $(journal api) "-policy=$POLICY" -listen=127.0.0.1:8081 -metrics=127.0.0.1:9181
run git-worker $(at_forge git-worker) $(journal git_worker) -metrics=127.0.0.1:9182
run merge-service $(at_forge merge-service) $(journal merge_service) $(cluster merge-service) $(recovery) -metrics=127.0.0.1:9183
run status-observer $(at_forge status-observer) $(journal observer) $(cluster status-observer) -metrics=127.0.0.1:9184
run backup $(backups) -metrics=127.0.0.1:9185
# The portal has a name of its own for the browser. All other services use 127.0.0.1, and a browser
# would send the portal's cookies to every port of that.
run portal -listen=127.0.0.1:8082 "-address=$PORTAL" -api=http://127.0.0.1:8081 -issuer=http://127.0.0.1:8080/realms/sanad "-client-secret-file=$secrets/portal/client" -graphs=http://127.0.0.1:3001 -metrics=127.0.0.1:9186
echo "The platform runs. The portal is at $PORTAL, the API at http://127.0.0.1:8081, and the logs are in lab/platform."
echo "On the command line, sign in with lab/bin/sanad auth login. Stop the platform with Ctrl-C."
while sleep 43200; do tokens; rotate; done &
wait -n # ends as soon as one of them does
echo "One process has ended. The end of its log says why:" >&2
tail -qn 1 "$work"/*.log >&2
exit 1
