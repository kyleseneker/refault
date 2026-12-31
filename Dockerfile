# The binaries come from `make image` or GoReleaser.
FROM scratch
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/refault /refault
ENTRYPOINT ["/refault"]
