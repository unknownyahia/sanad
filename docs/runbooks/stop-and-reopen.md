# Stop and reopen the platform

You stop the platform to get time: before an upgrade, while something has to be repaired, or when something looks wrong and nobody knows yet what it is. It also stops by itself when `main` or the recovery ledger holds something that nobody has checked.

You have to be an administrator of the platform. `make administrators NAMES="vera"` says who that is, and `sanad auth login` signs you in.

## What stops, and what goes on

| Stops | Goes on |
| --- | --- |
| New requests, and that includes rollbacks. People get the answer `restricted_mode`. | Every app that runs, with its autoscaler |
| Merges, also of requests that somebody has approved | Releases that have merged, up to their end |
| Proposals for requests that have none yet | The repair of apps in the cluster |
| | Reading, withdrawing a request, and revoking an image |

The clock of a request does not stop. 72 hours after it was made, a request without a merge ends, and somebody has to send it again.

## Stop

1. Pause new work, and say why. The reason stays in the record.

   ~~~bash
   sanad admin restrict --comment "The forge gets a new version" --watch
   ~~~

   The command ends when nothing from before the pause is left, usually after a few seconds. If it still goes on after two minutes, a merge has no clear end. Then go on with [MergeUnresolved](alerts.md#mergeunresolved).

2. See which requests wait. They stay where they are, and go on when you open the platform.

   ~~~bash
   make trace
   ~~~

The alert WritesStopped fires after a minute. If your work takes longer, [silence it](alerts.md#silence-an-alert) for that time.

Now do what you came for. Every process of the platform may be stopped and started meanwhile.

## Reopen

1. See what is in the way. No other alert than WritesStopped may be left at <http://127.0.0.1:9093>.

   ~~~bash
   sanad admin status
   ~~~

2. Open the platform.

   ~~~bash
   sanad admin open --comment "The forge has its new version"
   ~~~

   If `main` of a tenant holds a change from outside, or somebody still has emergency access, the platform stays closed. The answer says who has to do what, and [Emergency change](emergency-change.md) has the steps.

3. See that the requests that waited go on. That takes some seconds.

   ~~~bash
   make trace
   ~~~

## When the platform has stopped itself

`sanad admin status` then names the merge service instead of a person, and one of these reasons:

| Reason | What has happened | What to do |
| --- | --- | --- |
| `main of … holds the merge …, which was not validated` | Somebody has changed the rule on `main`, and a proposal was merged past the platform's checks. | Find out who it was, as [MainChangedOutside](alerts.md#mainchangedoutside) describes. Then `make put-back TENANT=...` undoes that merge and brings the rule back. |
| `the recovery ledger was replaced by an old copy` | The ledger on the recovery store no longer has all that was in it before. | Do not open the platform. Find the newer copy, and see who has changed the store. |

## Without the API or the sign-in

The database can stop the platform as well:

~~~sh
docker exec -i sanad-database psql -U postgres -d platform -c \
  "UPDATE platform.platform_state SET write_mode = 'restricted', mode_reason = 'the API is down'"
~~~

Open it with `sanad admin open`, as soon as the API is back. The database would not ask whether something is in the way.
