# Quickstart

You bring a small test service into the cluster, change it, find the way out of a release that fails, and remove it again. That takes about an hour. You do not need to know Kubernetes.

**Before you begin**

- The platform has to run. If <http://localhost:8082> does not open, [start it](runbooks/start-and-stop.md) first.
- Open a terminal in the folder of this project. All commands belong there.
- You play three people, because nobody can approve their own request. `dana` is a developer, `mona` and `rita` are maintainers. Give each of them a browser of their own, for example a normal window, a private window, and another browser.

Everybody has two passwords. One is for the platform. The other one is for the forge, the service that keeps the proposals and where people approve them. This shows them, those for the platform from the folder `keycloak`, and those for the forge from the folder `forge`:

~~~sh
head lab/secrets/keycloak/{dana,mona,rita} lab/secrets/forge/{mona,rita}
~~~

## 1. Sign in

1. As dana, open <http://localhost:8082> and sign in with the name `dana` and the password for the platform.
2. You see the apps of the tenant **team-alpha**. A tenant is a team with its own apps and its own share of the cluster. dana belongs only to this one, so the portal shows no other.

## 2. Ask for an app

The platform runs an image only if the company's build service has made and signed it. In the lab, this command plays the build service. It shows the addresses of two versions of a test service. Leave them on the screen, because you need them again:

~~~bash
make images
~~~

1. As dana, follow **Request a new app**. Write these three values, and leave everything else as it is. Two of them are wrong on purpose.

   | Field | What you write |
   | --- | --- |
   | **Name** | `hello` |
   | **Image** | `localhost:5001/approved/fixture:a` |
   | **Port** | `80` |

2. Press **Show the preview**. The page says what is wrong, and each mistake is a link to its field. The image needs its digest, the fingerprint of exactly this image, so that nobody can put another one behind the same name later. The port has to be 1024 or higher, because the app does not run as an administrator.
3. Correct both. The image is the address of `fixture:a` that `make images` has shown, and the port is `8080`. Press **Show the preview** again.
4. Now you see the whole configuration, also what you did not write. Nothing has been requested until here. Press **Request this app**.

The page of your request opens. After some seconds its state is **AwaitingApproval**. That means the proposal is in the forge, and somebody else has to approve it.

## 3. Approve it

1. As mona, open <http://localhost:8082> in the second browser, and sign in.
2. Under **Open requests**, follow **Review create hello in the forge**. The forge asks for a name and a password as well. Use `mona` and the password for the forge.
3. Read the proposal. The forge names `git-worker` as its author, because the platform writes every proposal. Who has asked for it stands in the box with the checks, in the line that begins with `sanad hello`. The forge also says that mona is not authorized to merge. That is right, because only the platform merges. Follow **Files changed** to see the file that it will bring to the cluster.
4. On that page, press **Finish review**, and then **Approve**.

You are done. The platform checks everything once more and merges by itself. Look at dana's browser: the state goes on to **Ready** without a click. That takes less than a minute.

## 4. See it work

Only the other apps of its tenant can reach an app. This command opens a way in from your computer. It runs until you stop it with Ctrl-C, so give it a terminal of its own:

~~~bash
kubectl --context kind-sanad -n team-alpha port-forward service/hello 8090:80
~~~

~~~bash
curl http://127.0.0.1:8090/
~~~

The answer names the version, `a`, and the Pod that has answered. A Pod is one running copy of the app. There are two, so that the app stays when one of them is lost.

## 5. Change it

1. As dana, follow **hello** and then **Change it**.
2. Put the address of `fixture:b` into **Image**. Write `FIXTURE_COLOR` into **Variable 1** and `green` into **Value 1**.
3. Press **Show the preview**. It lists exactly the two values that will change. Press **Request this change**.
4. As mona, approve it like in step 3. The link is now called **Review update hello in the forge**.

The new Pods start one by one, and an old one goes only when a new one is ready. So the app answers all the time. When dana's page says **Ready**, start the command from step 4 again. It holds on to one Pod, and that one was replaced. If you ask before that, `curl` gets an empty answer, and the command ends with `lost connection to pod`. That is normal after every change. Now `curl` shows version `b` and your variable.

## 6. A release that fails, and the way back

1. As dana, change hello again. This time write `FIXTURE_HEALTH` into **Variable 2** and `false` into **Value 2**. The test service then says that something is wrong with it. As mona, approve it.
2. dana's page first says **Progressing**. After about a minute it says **Blocked**, and why: **not_healthy**. Follow **hello**. The version from before still serves, and the page says that this is not the wanted one.
3. The page does not say which check fails, or what the app has answered there. The cluster knows both, and in the lab you can ask it:

   ~~~bash
   kubectl --context kind-sanad -n team-alpha get events --field-selector type=Warning --sort-by=.lastTimestamp
   ~~~

   The newest lines are about the new Pod: `Startup probe failed: HTTP probe failed with statuscode: 503`. So the app has answered with 503 instead of 200 when the cluster asked it whether it has started. [What an app needs](apps.md#when-a-release-does-not-become-ready) says more about that.
4. The platform would wait for 15 minutes. A maintainer can end that at once. As mona, go back to the portal. Under **Open requests**, follow **update hello**, write a **Reason**, and press **Stop waiting for this release**. The request ends as **Degraded**.
5. As dana, open the same request. On the page of hello, it is the first one under **Last operations**. Follow **an earlier release**. The list shows which releases were verified. Choose **Roll back** at the newest one of them, and press **Request the rollback of hello**.
6. As mona, approve it. hello is **Ready** again.

A rollback is a request like any other. That is why it has an approval, and why the record shows it.

## 7. More load, more Pods

1. As dana, change hello. Choose **As many as the load needs**, and write `2` into **Fewest Pods**, `4` into **Most Pods** and `50` into **Load to aim for, in percent**. As mona, approve it.
2. Start the command from step 4 again. Then give the app some work:

   ~~~bash
   for n in 1 2 3 4; do while curl -sf "http://127.0.0.1:8090/work?ms=500" >/dev/null; do :; done & done
   ~~~

3. Follow **hello**, and watch **Pods**. Within two minutes there are more of them.
4. End the work, in the same terminal in which you have started it. The number goes back after about five quiet minutes. You do not have to wait for that.

   ~~~bash
   kill $(jobs -p)
   ~~~

The end of step 8 shows what happens when nobody measures the load.

## 8. Something is away

Now you are the operator, who looks after the platform.

1. Stop the forge:

   ~~~bash
   docker stop sanad-forge
   ~~~

2. As dana, change hello, for example its **Value 1**. The platform takes the request, although nobody can propose it now. Its page says what is missing, **forge_unavailable**, and who has to do something about it.
3. Open <http://127.0.0.1:9093>, the page with the alerts. After about two minutes it has the alert **ServiceAway**, but only when you load it again, because it does not refresh by itself. Press **Expand all groups**, and then **Info** at this alert. It says what this means for everybody, and names its runbook. Open that place: [ServiceAway](runbooks/alerts.md#serviceaway). The repair is one command. It starts whatever is missing, and leaves alone what runs:

   ~~~bash
   make services
   ~~~

4. dana's request goes on, and nobody had to send it again. The platform tries again after pauses that become longer. So this can take as long as the forge was away, but never more than about five minutes. Then the state changes to **AwaitingApproval**. dana does not want the change after all: write a **Reason** and press **Withdraw the request**.

The forge has forgotten who was signed in there. So it asks mona for name and password again at the next request.

Not every fault stops an app. Take away what measures the load:

~~~bash
kubectl --context kind-sanad -n kube-system scale deployment metrics-server --replicas=0
~~~

After about two minutes, the page of hello still says **Ready**, because the app works. It adds that the autoscaler gets no load figures, so the number of Pods stays as it is. The alert for that is [AutoscalerBlind](runbooks/alerts.md#autoscalerblind), and it comes about two minutes later. Its runbook brings the figures back:

~~~bash
make metrics
~~~

## 9. Remove it

1. As rita, sign in at the portal. Choose **team-alpha**, then **hello**, and follow **Decommission it**. Write `hello` into **Name of the app**, so that nobody removes the wrong one by mistake. Press **Request the removal of hello**.
2. As mona, approve it. A removal needs two maintainers, one who asks and one who approves. The state goes on to **Deleted**. The other apps of the tenant do not notice.
3. The name is still reserved. To set it free, rita follows **hello** and **Archive it**, writes the name again, and presses **Request the end of hello**. When mona has approved that, the state goes on to **Archived**. That takes about two minutes, because the platform waits until no old change of hello can still arrive.

## The same on the command line

Everything that dana does in steps 1 to 6 also works in a terminal. The sign-in opens the browser once, and mona approves in the forge as before. Both ways ask the same API, so you can change between them at any time.

~~~bash
make cli
export PATH=$PWD/lab/bin:$PATH SANAD_TENANT=team-alpha
sanad auth login
~~~

Whoever is signed in with the browser is signed in here too. The last line says who that is. If it is not dana, type `sanad auth login --no-browser`, and open the link that it shows in dana's browser. The app is described in a file:

~~~bash
cat >lab/hello.yaml <<END
name: hello
spec:
  image: $(make images | awk '/fixture:a/ {print $2}')
  port: 8080
  resources:
    requests: {cpu: 100m, memory: 64Mi}
    limits: {cpu: 500m, memory: 128Mi}
END
sanad app plan --file lab/hello.yaml
~~~

`plan` changes nothing. The next command sends the request and shows every state until the app is Ready. The line with AwaitingApproval has the link for mona:

~~~bash
sanad app create --file lab/hello.yaml --watch
~~~

Change the file and send it again:

~~~bash
sed -i "s|image: .*|image: $(make images | awk '/fixture:b/ {print $2}')|" lab/hello.yaml
sanad app update --file lab/hello.yaml --watch
~~~

This shows how the app is, and which releases it had. With one of them you can go back:

~~~bash
sanad app status --name hello
sanad app history --name hello
sanad app rollback --name hello --revision RELEASE --watch
~~~

When you are done, remove hello like in [step 9](#9-remove-it).

## What next

- [What an app needs, and what its states mean](apps.md)
- [The command line](cli.md), also for scripts
- [The runbooks](runbooks/), for whoever looks after the platform
