FROM gcr.io/distroless/static-debian13:nonroot
ARG TARGETARCH
COPY bin/${TARGETARCH}/kube-jit /kube-jit
ENTRYPOINT ["/kube-jit"]
