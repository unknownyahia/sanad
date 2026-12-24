# `make controller` builds the static binary first, so there is no base image to trust or
# pull. The controller talks only to the Kubernetes API, whose certificate it gets from its Pod.
FROM scratch
COPY --chmod=755 application-controller /application-controller
USER 65532:65532
ENTRYPOINT ["/application-controller"]
