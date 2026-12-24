# Images: how they get in, and how to stop one

## How an image gets in

Nobody approves an image by hand. When the first request with an image is about to be merged, the platform checks three things, and then remembers the answer for good:

1. The image comes from the company's registry, from the folder `approved`.
2. It has the signature of the company's build service.
3. It has a record of how it was built, and that names the build service as well.

Then the platform copies the image to the recovery store. The cluster starts no Pod with an image that has not been through this. In the lab, `make images` plays the build service.

This lists what was decided so far:

~~~bash
kubectl --context kind-sanad -n platform-system get configmap image-decisions -o jsonpath='{.data}'
~~~

## When a request waits or fails because of its image

| Reason | What to do |
| --- | --- |
| `policy_blocked` | The signature or the record is missing, or somebody else has made it. The build service has to build the image again. Do not sign it by hand: then nobody knows any more what is in it. |
| `image_unverified` | The platform cannot finish the check, because the registry, the recovery store, or the cluster does not answer. [ServiceAway](alerts.md#serviceaway) or [OperationStuck](alerts.md#operationstuck) says more. The request goes on by itself. |
| `image_revoked` | Somebody has revoked the image. The app needs another one. |
| `image_pull_failed` | A worker cannot fetch the image. If the registry is there, the image can be damaged. The platform compares what it approved with its copies every five minutes, and brings back what the registry has lost. |

## Revoke an image

Do this when an image is harmful, for example because of a security hole. It is for good.

1. Revoke it, and say why. The command asks for the first 12 characters of the digest, so that nobody takes the wrong one.

   ~~~bash
   sanad admin revoke IMAGE --comment "It sends passwords to a stranger" --watch
   ~~~

   It ends when no Pod can start with the image any more.

2. See who needs another image, and tell their maintainers:

   ~~~bash
   sanad admin revocations
   ~~~

**Pods that run already go on.** Stopping them would take the app away from everybody who uses it, and the operator cannot know how bad that is. The app is Ready, says **image_revoked**, and gets no new Pod. If it must not run for another minute, delete its Pods. The cluster then refuses every new one with this image, and the app is down until it has a release with another one:

~~~bash
kubectl --context kind-sanad -n team-gamma delete pods -l sanad.internal/app=hello
~~~

**Without the API,** `make revoke IMAGE=... REASON="..."` does the same as step 1.
