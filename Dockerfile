# The binary is built outside the image by `make build-linux`: static, CGO
# disabled, reproducible flags. The image only adds CA certificates and a
# non-root user around it.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG TARGETARCH=amd64
COPY bin/shadowlane-linux-${TARGETARCH} /usr/local/bin/shadowlane
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/shadowlane"]
