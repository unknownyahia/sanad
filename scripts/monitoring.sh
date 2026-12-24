#!/usr/bin/env bash
# Starts the monitoring beside the lab cluster: Prometheus, Alertmanager, the probes and Grafana.
# `make monitoring` calls it, also after a change of the files in deploy/monitoring and after
# `make lab`, because every new cluster has another address and another certificate.
#
# The alerts go to nobody but the page of Alertmanager, unless lab/secrets/alertmanager/receiver
# holds the address of a webhook.
#
# tests/m4 starts a second monitoring beside this one, with its own folders and ports. The names
# in capitals are for that.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
umask 077
context=kind-sanad
export WORK=${WORK:-$PWD/lab/monitoring} SECRETS=${SECRETS:-$PWD/lab/secrets}
mkdir -p "$WORK"/{config,prometheus,alertmanager,grafana} "$SECRETS"/{prometheus,alertmanager,grafana}

kubectl config view --raw --minify --context "$context" -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d >"$WORK/config/cluster-ca.crt"
server=$(kubectl config view --minify --context "$context" -o jsonpath='{.clusters[0].cluster.server}')
# scripts/platform.sh replaces the token every twelve hours.
kubectl --context "$context" create token monitoring -n platform-system --duration=24h >"$SECRETS/prometheus/cluster-token"
[ -s "$SECRETS/grafana/admin" ] || openssl rand -hex 20 >"$SECRETS/grafana/admin"

receiver=nobody
if [ -s "$SECRETS/alertmanager/receiver" ]; then receiver=somebody; fi
sed -e "s|API_SERVER|${server#https://}|" -e "${ADDRESSES:-}" deploy/monitoring/prometheus.yml >"$WORK/config/prometheus.yml"
sed "s|RECEIVER|$receiver|" deploy/monitoring/alertmanager.yml >"$WORK/config/alertmanager.yml"
cp deploy/monitoring/{rules,probes}.yml "$WORK/config/"
python3 deploy/monitoring/dashboards.py "$WORK/config/dashboards"

# They read these files at their start only. With a mistake in one of them, this ends with an error.
LAB_UID=$(id -u) LAB_GID=$(id -g) docker compose -f deploy/monitoring/compose.yaml up -d --wait --force-recreate
echo "Dashboards: http://127.0.0.1:${GRAFANA:-3001} as admin, with the password in lab/secrets/grafana/admin."
echo "Alerts:     http://127.0.0.1:${ALERTMANAGER:-9093}$([ $receiver = somebody ] && echo ", and the receiver in lab/secrets/alertmanager/receiver")"
