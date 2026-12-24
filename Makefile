# Shortcuts for the lab and the contract tests. Run `make` to list them.
# docs/development.md says when to use each one.

CLUSTER  ?= sanad
CONTEXT  ?= kind-$(CLUSTER)
CALICO   ?= https://raw.githubusercontent.com/projectcalico/calico/v3.33.1/manifests/calico-vxlan.yaml
ARGOCD   ?= https://raw.githubusercontent.com/argoproj/argo-cd/v3.6.7/manifests/core-install.yaml
METRICS  ?= https://github.com/kubernetes-sigs/metrics-server/releases/download/v0.9.2/components.yaml
POSTGRES ?= postgres:18
IMAGES   ?= localhost:5001/approved
DSN      ?= postgresql://postgres:lab@127.0.0.1:54329/postgres

K        := kubectl --context $(CONTEXT)
D        := deploy/base
T        := contracts/tests
PY       := lab/venv/bin/python -B

# A new resource definition has no status for a moment, and kubectl then gives up at once.
WAIT_FOR  = @for i in 1 2 3 4 5; do $(K) wait --for=condition=Established $(1) --timeout=60s && exit 0; sleep 2; done; exit 1

.PHONY: help doctor check check-db test fixture images lab cluster contracts scan argocd metrics services services-stop services-down database check-journal cli \
        controller platform tenant administrators emergency emergency-end put-back revoke backup restore hold-syncs recover trace monitoring monitoring-stop \
        check-controller check-cluster check-argocd check-monitoring down

help:            ## Show this list
	@awk -F ':.*## ' '/^[a-z-]+:.*## / {printf "  make %-16s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

doctor:          ## Check that this computer is ready for the lab
	@bash setup.sh --check

# The file "ready" appears only after the download has worked, so a failed one is repeated.
lab/venv/ready: $(T)/requirements.txt
	python3 -m venv lab/venv
	lab/venv/bin/pip install -q -r $(T)/requirements.txt
	@touch $@

check: lab/venv/ready ## Contract tests that need no server (under a minute)
	$(PY) $(T)/check_contracts.py
	$(PY) $(T)/check_merge_protocol.py
	$(PY) $(T)/test_merge_rules.py
	$(PY) $(T)/test_ledger.py
	$(PY) tests/m5/test_figures.py
	$(PY) tests/m5/results.py --check

check-db: lab/venv/ready ## Journal tests on PostgreSQL 18 in Docker, or on DSN=...
ifeq ($(origin DSN),file)
	docker rm -f -v sanad-check-db >/dev/null 2>&1 || true
	docker run -d --name sanad-check-db -e POSTGRES_PASSWORD=lab -p 127.0.0.1:54329:5432 $(POSTGRES) >/dev/null
	@for i in $$(seq 60); do docker exec sanad-check-db pg_isready -q -h 127.0.0.1 -U postgres && exit 0; sleep 1; done; \
	  echo "PostgreSQL did not start"; exit 1
	$(PY) $(T)/test_schema.py "$(DSN)"; result=$$?; docker rm -f -v sanad-check-db >/dev/null; exit $$result
else
	$(PY) $(T)/test_schema.py "$(DSN)"
endif

test: lab/venv/ready ## Go tests, and that Go is compared with the current Python reference
	$(PY) internal/mergerules/testdata/generate.py --check
	$(PY) internal/application/testdata/generate.py --check
	go vet ./...
	go test -p 4 ./...

# Without times and other traces of the build, the same source gives the same digest every
# time. versions.lock holds the two digests, and M0-02 compares them.
fixture:         ## Build the test service as two images, IMAGES/fixture:a and :b
	@for v in a b; do \
	  mkdir -p lab/fixture/$$v && \
	  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$$v" \
	    -o lab/fixture/$$v/fixture-service cmd/fixture-service/main.go && \
	  SOURCE_DATE_EPOCH=0 docker build -q --provenance=false -f cmd/fixture-service/Dockerfile \
	    --output type=image,name=$(IMAGES)/fixture:$$v,rewrite-timestamp=true lab/fixture/$$v || exit 1; \
	done

images:          ## Play the build service: sign the two images of the test service, and show their addresses
	@$(MAKE) -s fixture >/dev/null
	@python3 scripts/signing.py $(IMAGES)/fixture:a $(IMAGES)/fixture:b

lab: doctor cluster argocd metrics ## Create the lab cluster with Argo CD, metrics-server and the platform contracts

cluster:         ## Create the kind cluster, its network and the platform contracts
	kind create cluster --name $(CLUSTER) --config deploy/local/kind.yaml
	$(K) apply --server-side -f $(CALICO)
	$(K) -n kube-system rollout status daemonset/calico-node --timeout=900s
	$(K) wait --for=condition=Ready node --all --timeout=300s
	@$(MAKE) -s contracts

contracts:       ## Bring the platform's resource, rights and admission rules in the cluster up to date
	$(K) apply -f $(D)/application-crd.yaml
	$(call WAIT_FOR,-f $(D)/application-crd.yaml)
	$(K) apply -f $(D)/platform.yaml
	$(K) apply -f $(D)/admission.yaml

argocd:          ## Install Argo CD and remove the rights it does not need
	$(K) create namespace argocd --dry-run=client -o yaml | $(K) apply -f -
	$(K) apply -n argocd --server-side --force-conflicts -f $(ARGOCD)
	$(call WAIT_FOR,crd/applications.argoproj.io crd/appprojects.argoproj.io)
	$(K) apply --server-side --force-conflicts -f $(D)/argocd.yaml
	$(K) -n argocd scale deployment argocd-applicationset-controller --replicas=0
	$(K) -n argocd rollout restart deployment/argocd-repo-server statefulset/argocd-application-controller
	$(K) -n argocd rollout status deployment/argocd-repo-server --timeout=600s
	$(K) -n argocd rollout status statefulset/argocd-application-controller --timeout=600s

# Nobody has signed the certificates of kind's nodes, so metrics-server must not check them. Its manifest
# names no number of Pods, so without the second line it would stay away after somebody has stopped it.
metrics:         ## Install metrics-server, which the autoscaler needs, or repair it
	curl -sSfL $(METRICS) | sed 's/^\( *- \)--metric-resolution=15s$$/&\n\1--kubelet-insecure-tls/' | $(K) apply -f -
	$(K) -n kube-system scale deployment/metrics-server --replicas=1
	$(K) -n kube-system rollout status deployment/metrics-server --timeout=300s

cli:             ## Build the command line as lab/bin/sanad. docs/cli.md describes it
	go build -trimpath -o lab/bin/sanad ./cmd/sanad

# The ledger must never be replaced by an older one, so the first choice of a store is kept.
RECOVERY_STORE ?= $(or $(shell cat lab/platform/store 2>/dev/null),$(CURDIR)/lab/platform/recovery)
FORGE    ?= http://127.0.0.1:3000
FORGE_TOKEN ?= lab/secrets/forge/platform-operator.token
OPERATOR  = -forge $(FORGE) -forge-token-file $(FORGE_TOKEN) -forge-password-file lab/secrets/forge-admin
# `make restore` leaves this file when the forge came back from a copy, and `make recover` takes it away.
FORGE_COPY ?= lab/recovery/forge-copy
# Where the processes keep their local copies. Two of them have the whole ledger.
WORK     ?= lab/platform
LEDGERS   = $(WORK)/merge-service/ledger.git,$(WORK)/recover/ledger.git
# The commit of the admission rules, whose images are trusted, and which build service has to have
# made them. In the lab, scripts/signing.py stands in for that one.
export POLICY ?= $(shell git log -1 --format=%H -- $(D)/admission.yaml)
export TRUST  = -image-key=lab/secrets/cosign/release.pub -image-builder=https://sanad.internal/builders/lab -policy=$(POLICY)
# The journal, as the operator's commands open it.
JOURNAL  ?= postgres://sanad_operator@127.0.0.1:5432/platform
BOOK      = -database $(JOURNAL) -database-password-file lab/secrets/journal/operator
KEYCLOAK  = -keycloak http://127.0.0.1:8080 -keycloak-password-file lab/secrets/keycloak.env
# As a browser reaches it. The other services are at 127.0.0.1, and cookies do not tell ports apart.
PORTAL   ?= http://localhost:8082

platform:        ## Run the platform beside the cluster until Ctrl-C. Needs `make lab services controller`
	go build -p 4 -trimpath -o lab/bin/ ./cmd/platform-api ./cmd/git-worker ./cmd/merge-service ./cmd/status-observer ./cmd/backup ./cmd/portal ./cmd/platform-setup ./cmd/emergency ./cmd/sanad
	lab/bin/platform-setup -database postgres://postgres@127.0.0.1:5432/platform -database-password-file lab/secrets/database \
	  -logins lab/secrets/journal -ledger $(RECOVERY_STORE)/ledger.git -recovery-login lab/secrets/recovery $(OPERATOR) -forge-tokens lab/secrets/forge \
	  -forge-copy $(FORGE_COPY) -portal $(PORTAL) -portal-secret-file lab/secrets/portal/client $(KEYCLOAK)
	$(EMERGENCY) -end-expired
	lab/bin/backup -store $(RECOVERY_STORE)/backups -login lab/secrets/backup -install
	@mkdir -p lab/platform && echo '$(RECOVERY_STORE)' >lab/platform/store
	RECOVERY_STORE=$(RECOVERY_STORE) PORTAL=$(PORTAL) bash scripts/platform.sh

tenant:          ## Set a tenant up, or bring a changed description into force: make tenant FILE=deploy/local/team-alpha.yaml
	@go build -p 4 -trimpath -o lab/bin/ ./cmd/tenant-setup
	@lab/bin/tenant-setup $(OPERATOR) -forge-in-cluster http://sanad-forge:3000 -forge-passwords lab/secrets/forge $(KEYCLOAK) \
	  $(BOOK) -mirrors $(RECOVERY_STORE)/mirrors -context $(CONTEXT) $(FILE)

administrators:  ## Say who may use `sanad admin`: make administrators NAMES="vera". Whoever is not named loses it
	@go build -p 4 -trimpath -o lab/bin/ ./cmd/tenant-setup
	@lab/bin/tenant-setup $(OPERATOR) $(KEYCLOAK) $(BOOK) -administrators '$(NAMES)'

# The way past the merge service. docs/runbooks/emergency-change.md says when to use it.
EMERGENCY = lab/bin/emergency -forge $(FORGE) -forge-token-file $(FORGE_TOKEN) $(BOOK)
emergency:       ## Let one person push to main for a while: make emergency TENANT=... PERSON=... MINUTES=30 REASON="..."
	@go build -p 4 -trimpath -o lab/bin/ ./cmd/emergency
	@$(EMERGENCY) -person '$(PERSON)' -minutes $(or $(MINUTES),30) -reason '$(REASON)' '$(TENANT)'

emergency-end:   ## Take such a right back, if the command above could not do it: make emergency-end TENANT=...
	@go build -p 4 -trimpath -o lab/bin/ ./cmd/emergency
	@$(EMERGENCY) -end '$(TENANT)'

put-back:        ## Give main of a tenant the content of the last merge again: make put-back TENANT=...
	@go build -p 4 -trimpath -o lab/bin/ ./cmd/emergency
	@$(EMERGENCY) -put-back '$(TENANT)'

revoke:          ## Revoke an image without the API: make revoke IMAGE=...@sha256:... REASON="..."
	@RECOVERY_STORE=$(RECOVERY_STORE) bash scripts/platform.sh revoke '$(IMAGE)' '$(REASON)'

backup:          ## Copy the journal and the forge to the recovery store now, for example before an upgrade
	@RECOVERY_STORE=$(RECOVERY_STORE) bash scripts/platform.sh backup

# A forge that came back from a copy has an older main. Argo CD would bring every app back to that release,
# so it stands still until the recovery has ended.
SYNCS    ?= --all
SYNC      = $(K) annotate applications.argoproj.io $(SYNCS) -n argocd --overwrite argocd.argoproj.io/skip-reconcile
hold-syncs:
	@if kubectl config get-contexts -o name | grep -qx $(CONTEXT); then $(SYNC)=true >/dev/null && echo "Argo CD stands still until make recover has ended."; fi

# The key of the backup process cannot read a copy, so this takes your own.
image_of = $$(sed -n '/^  $(1):/,/image:/s/^ *image: //p' deploy/local/compose.yaml)
restore:         ## Fill new volumes for the journal and the forge from the recovery store. docs/runbooks/restore.md says when
	@go build -p 4 -trimpath -o lab/bin/ ./cmd/backup
	@mkdir -p lab/recovery/wal
	@[ "$(ONLY)" = database ] || $(MAKE) -s hold-syncs
	@lab/bin/backup -store $(RECOVERY_STORE)/backups -log lab/recovery/wal -restore $(LAB) $(if $(ONLY),-only $(ONLY)) $(if $(BEFORE),-before $(BEFORE)) $(if $(DESPITE_GAP),-despite-gap) \
	  -database-image "$(call image_of,database)" -forge-image "$(call image_of,forge)" -forge-copy $(FORGE_COPY)

recover:         ## Say what a loss has left behind. With REASON="..." put it in order, INCIDENT=... is when it was
	@go build -p 4 -trimpath -o lab/bin/ ./cmd/platform-recover
	@lab/bin/platform-recover -forge $(FORGE) -forge-token-file $(FORGE_TOKEN) -forge-copy $(FORGE_COPY) $(BOOK) \
	  -store $(RECOVERY_STORE) -ledger-copies $(LEDGERS) $(TRUST) -data $(WORK)/recover -reason '$(REASON)' -incident '$(INCIDENT)'
	@if [ -n '$(REASON)' ] && kubectl config get-contexts -o name | grep -qx $(CONTEXT); then $(SYNC)- >/dev/null; fi

trace:           ## Show the open operations, or everything that happened to one: make trace ID=...
	@python3 scripts/trace.py $(ID)

monitoring:      ## Start Prometheus, the alerts and Grafana, or bring a changed file into force
	@bash scripts/monitoring.sh

monitoring-stop: ## Stop the monitoring and keep its data
	docker compose -f deploy/monitoring/compose.yaml down

check-monitoring: lab/venv/ready ## Tests of the alert rules on invented figures (under a minute)
	$(PY) tests/m4/m4_01_rules.py

scan: lab/venv/ready ## List the parts of the platform's programs, and look for known holes in them
	$(PY) tests/m5/m5_01_scan.py

# Whose data the services have. A second lab on the same computer, in another folder, chooses a name of
# its own once, with make services LAB=second, and its folder remembers it.
LAB      ?= $(or $(shell cat lab/name 2>/dev/null),sanad)
# Your own user ID lets the database write its archive into lab/recovery.
SERVICES := LAB_UID=$$(id -u) LAB_GID=$$(id -g) docker compose -p $(LAB) -f deploy/local/compose.yaml

PEOPLE   ?= dana mona omar rita lina vera

services:        ## Start the forge, the database, the registry and Keycloak beside the cluster
	@bash scripts/secrets.sh $(LAB)
	@mkdir -p lab/recovery/wal
	$(SERVICES) up -d --wait $(ONLY)
	$(if $(filter forge,$(or $(ONLY),forge)),@bash scripts/forge_admin.sh)
	$(if $(filter keycloak,$(or $(ONLY),keycloak)),@python3 scripts/people.py $(PEOPLE))

services-stop:   ## Stop those services and keep their data
	$(SERVICES) down

# Whoever opens the project in another folder must not delete the data of this one by mistake. The next database starts its file names from the beginning again, and the archive never
# replaces a file. So the old archive makes room, and stays usable for a restore.
services-down:   ## Delete those services and everything stored in them, but keep the journal's archive
	@[ -s lab/secrets/database ] || { echo "This folder has started no services. If there is data on this computer, it belongs to another folder."; exit 1; }
	$(SERVICES) down --volumes
	@mkdir -p lab/recovery/old lab/recovery/wal
	@mv lab/recovery/wal "lab/recovery/old/$$(date +%m%d-%H%M%S)"

database:        ## Prepare the journal's database: run missing migrations, give each process its login
	go run ./cmd/platform-setup -database postgres://postgres@127.0.0.1:5432/platform \
	  -database-password-file lab/secrets/database -logins lab/secrets/journal

check-journal:   ## Go tests of the platform's processes, with the lab's database (about a minute)
	JOURNAL_SERVER=127.0.0.1:5432 go test -count=1 -p 4 ./internal/...

# Built like the test service, so the same source gives the same digest. The Deployment names
# the digest, so the cluster runs exactly what was built here.
CONTROLLER := localhost:5001/platform/application-controller

controller:      ## Build the application controller and run two replicas in the lab. Needs the registry
	@mkdir -p lab/application-controller
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -p 4 -trimpath -buildvcs=false -ldflags "-s -w" \
	  -o lab/application-controller/application-controller ./cmd/application-controller
	SOURCE_DATE_EPOCH=0 docker build -q --provenance=false -f cmd/application-controller/Dockerfile \
	  --output type=image,name=$(CONTROLLER):lab,rewrite-timestamp=true lab/application-controller
	docker push -q $(CONTROLLER):lab
	image=$(CONTROLLER)@$$(docker buildx imagetools inspect $(CONTROLLER):lab --format '{{.Manifest.Digest}}') && \
	  sed "s|IMAGE|$$image|" $(D)/application-controller.yaml | $(K) apply -f -
	$(K) -n platform-system rollout status deployment/application-controller --timeout=180s

check-controller: ## Tests of the application controller's loop on the lab cluster (under a minute)
	CONTEXT=$(CONTEXT) go test -count=1 -p 4 ./internal/application/...

check-cluster: lab/venv/ready ## Kubernetes contract tests on the lab cluster (about two minutes)
	CONTEXT=$(CONTEXT) $(PY) $(T)/test_kubernetes.py

check-argocd: lab/venv/ready ## Argo CD checks. Needs READ_URL and PUSH_URL, see the script (20 minutes)
	CONTEXT=$(CONTEXT) $(PY) $(T)/test_argocd.py --read-url '$(READ_URL)' --push-url '$(PUSH_URL)' $(ARGS)

down:            ## Delete the lab cluster and everything in it
	kind delete cluster --name $(CLUSTER)
