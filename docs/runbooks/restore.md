# Bring the platform back after a loss

Use this page when a store of the platform is gone, damaged, or older than it was: the database, the forge, the registry, the cluster, the recovery store, or the whole laptop. [Emergency change](emergency-change.md) also sends you here, when somebody has replaced the history of `main`.

**The apps go on.** The cluster needs none of these stores for what it already runs. Until you are through, nobody can deploy.

**No app goes back to an old release.** `main` in a copy of the forge is older than what runs. So `make restore` tells Argo CD to stand still, and `make recover` lets it go on when `main` is right again. The apps show as Unknown meanwhile.

**`make recover` never guesses.** It compares the stores and gives each of them what the others prove. What nobody can prove stays as it is, and the command names it.

You need the folder `lab/secrets`, and your own SSH key for the recovery store. The key of the backup process can add copies there, and can read none.

## 1. Before anything else

1. Stop the platform with Ctrl-C in the window of `make platform`.
2. Write down when the loss happened, as exactly as you know it.
3. Throw nothing away. On the old disk, `lab/recovery/wal` can hold the last minute of the journal, which the recovery store does not have yet. If you can still read that folder, put it into its place here.

## 2. Fill the lost stores

Take the row that fits. After the loss of several stores, take the last row.

| What is lost | Commands |
| --- | --- |
| The database | `docker rm -f sanad-database`, `docker volume rm sanad_database`, `make restore ONLY=database`, `make services ONLY=database` |
| The forge | `docker rm -f sanad-forge`, `docker volume rm sanad_forge`, `make restore ONLY=forge`, `make services ONLY=forge` |
| The registry | `make services ONLY=registry`, `make controller`. The images of the apps come back in step 3 |
| The cluster | `make down`, `make lab`, `make controller` |
| The recovery store | None. In step 3, name the new place with every `make recover`, as in `make recover RECOVERY_STORE=you@computer:folder`, and then once more with `make platform`. From then on, every command knows it. |
| The whole laptop | `bash setup.sh`, `lab/secrets` from your own copy, `make lab`, `make restore RECOVERY_STORE=you@computer:folder`, `make services controller` |

`make restore` takes the newest copies and never touches a volume that exists. Use `BEFORE=2026-12-24T09:00:00Z` for older ones, for example if the newest copy holds the damage already.

A database that came back from a copy closes itself. It can be read, and nobody can write before step 3 is over.

If there is no copy of the forge, `make services ONLY=forge` makes an empty one. Step 3 then fills it from the mirrors of the repositories.

If there is no copy of the journal, start with `make services ONLY=database`, `make platform` and `make tenant` for every tenant. Stop `make platform` again, and go on with step 3. Every merge comes back from the ledger. The history then names people only by a number, and every request that was not merged is lost.

## 3. Put the stores together again

1. See what the command would do. This changes nothing.

   ~~~bash
   make recover
   ~~~

2. Let it do that. The reason stays in the record. The time is that of the loss.

   ~~~bash
   make recover REASON="the disk with the database failed" INCIDENT=2026-12-24T09:00:00Z
   ~~~

   If something has to be decided first, the command ends with an error and says what. Do that, and repeat the command. After an interruption, repeat it as well.

3. Start the platform, in a window of its own. It settles what had begun before the loss, and takes no new work.

   ~~~sh
   make platform
   ~~~

4. Do this for every tenant, and name everybody who shall be an administrator. The journal can have lost a role or an account that is newer than its copy.

   ~~~sh
   make tenant FILE=deploy/local/team-alpha.yaml
   make administrators NAMES="vera"
   ~~~

   If a command says that the forge does not answer, repeat it after a minute. Once it runs, the platform makes a daily copy if one is due, and the forge stands still for that.

The lines of the command begin with one of these words:

| Line | What it means for you |
| --- | --- |
| `done` | A store has something again that another one proved. Nothing to do. |
| `lost` | Nobody can bring this back. Tell the people whom it concerns. Whoever had made such a request sends it again. |
| `to do` | Only a person can do this. The platform may not open before it is done. |

## 4. Open the platform

1. See what is in the way.

   ~~~bash
   sanad admin status
   ~~~

   If `main` of a tenant holds something that nobody can prove, `make put-back TENANT=...` gives it the content of the last proven merge.

2. Open it.

   ~~~bash
   sanad admin open --comment "The database is back, and the report is read"
   ~~~

3. Take one new change from the request to Ready. Only that shows that everything works together, and the recovery ends there.

4. Start the monitoring again with `make monitoring`, and make fresh copies with `make backup`.

5. [Write down what happened](alerts.md#write-down-what-happened).

## When the command stops

- **"the surviving copies have diverged"**, **"have diverged"** or **"call the recovery approver"**: two stores contradict each other. Somebody may have changed one of them on purpose. The recovery approver decides which one counts. Do not delete either.
- **"the volume … exists already"**: the old data is still there. Look whether somebody needs it before you delete it.
- **"the log has a gap"**: a part of the journal's log is missing. Look for it on the old disk first. Without it, the journal can only come back as it was before the gap. The message says how.

## What no copy holds

- **`lab/secrets`.** The most important file in it is the key that signs images. Without it, every image has to be signed again with a new key. Keep a copy of the folder in a safe place, outside this laptop and outside the recovery store.
- **The sign-in.** Keycloak stands in for the company's own service, which has its own backup. If its volume is lost, everybody gets a new ID, and the journal takes them for new people. Then `make tenant` refuses to give them their old accounts, and the owner of the platform has to decide.
- **Secrets that an app names.** They are only in the tenant's namespace. If the cluster was lost, whoever made them makes them again.
- **A quota or a role that is newer than the copy of the journal.** Nothing but the journal knew it.
- **The figures of the monitoring and the logs of the processes.**
