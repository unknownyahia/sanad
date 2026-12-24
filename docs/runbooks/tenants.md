# Tenants and their people

A tenant is a team with its own apps, its own people, and its own share of the cluster. This page is for the operator.

## Set up a tenant

1. Everybody needs an account at the sign-in. In a company they have one. In the lab, this makes one, with a password in `lab/secrets/keycloak/ivan`:

   ~~~bash
   python3 scripts/people.py ivan
   ~~~

2. Describe the tenant in a file, for example `deploy/local/team-gamma.yaml`. People have the names that they sign in with.

   ~~~yaml
   name: team-gamma
   developers: [ivan]
   maintainers: [mona, rita]
   quota: {pods: 10, cpu: "2", memory: 4Gi}
   ~~~

   The name can have small letters, digits, and hyphens, and stays for good. The tenant needs two maintainers, because a removal needs one who asks and one who approves. The quota is what all its apps may use together. An `auditors` list is for people who only read.

3. Bring it into force:

   ~~~bash
   make tenant FILE=deploy/local/team-gamma.yaml
   ~~~

   The command says what it does in the forge, the journal, and the cluster. The last line says that the tenant is active. If something interrupts it, repeat it.

4. Keep the file in Git. It says who belongs to the tenant, and why that has changed.

Somebody who is an administrator, but cannot use this computer, can write the wish down: with `sanad admin add-tenant`, or in the portal under **Tenants and quotas**. The tenant then waits as Provisioning until you do the steps above.

## Change who belongs to it

Change the file, and run `make tenant` with it again.

- **Somebody who is no longer in the file** loses the role at once. The next click in the portal says so. Their approvals of open requests no longer count, and the forge closes the repository to them.
- **Somebody who is new in the file** can begin when the command has ended.
- **Somebody who leaves the company** has to go from the file of every tenant, and their account at the sign-in has to be closed. A session that is still open then ends within five minutes.

Whoever has another name in the forge, or a second account there, needs a line that says so. Otherwise they could approve their own request with the other account:

~~~yaml
forgeAccounts: {dana: [dana, dana-2]}
~~~

## Change its quota

~~~bash
sanad admin quota team-gamma --pods 12 --cpu 3 --memory 6Gi --watch
~~~

New requests are measured with it at once, and `--watch` waits until the cluster has it too. Pods that run already stay, even if they are more than the new quota allows. If an app waits for room, Kubernetes tries again after pauses that double each time, up to 17 minutes. Change the file of the tenant as well, or the next `make tenant` brings the old numbers back.

## Give an app a password

An app gets passwords from a Secret in the tenant's part of the cluster. Only you can put one there:

~~~bash
kubectl --context kind-sanad -n team-gamma create secret generic hello-keys --from-literal=api="$(openssl rand -hex 20)"
~~~

The developer then names the Secret, here `hello-keys`, and its key, here `api`, under **Values from Secrets** in the portal or under `secretRefs` in the file of the app. Nobody sees the value.

A Pod reads the value once, when it starts. So a changed one counts from the next release on. The platform has no copy of a Secret, so keep the value somewhere safe.

## Remove a tenant

There is no command for that yet. Let the maintainers decommission and archive every app. Then put two people of your own team into the file, because a tenant needs a developer and a maintainer, and set the quota to a single Pod. Nobody else can see the tenant any more, and its record stays.
