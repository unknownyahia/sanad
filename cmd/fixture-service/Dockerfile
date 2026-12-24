# `make fixture` builds the static binary first, so there is no base image to trust or pull.
# The fixed mode is part of the digest, which otherwise depends on the builder's umask.
FROM scratch
COPY --chmod=755 fixture-service /fixture-service
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/fixture-service"]
