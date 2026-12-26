FROM gcr.io/distroless/static-debian13:nonroot
COPY bin/kube-jit /kube-jit
ENTRYPOINT ["/kube-jit"]
