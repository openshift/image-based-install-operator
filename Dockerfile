FROM registry.ci.openshift.org/ocp/builder:rhel-9-golang-1.26-openshift-5.0 as builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /opt/app-root/src

# Copy vendored dependencies first so source edits can reuse this layer.
COPY vendor/ vendor/

# Copy the Go module manifests together.
COPY go.mod go.sum ./

# Copy the go source
COPY cmd/ cmd/
COPY api/ api/
COPY controllers/ controllers/
COPY internal/ internal/

RUN CGO_ENABLED=1 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -mod=vendor -o build/manager cmd/manager/main.go
RUN CGO_ENABLED=1 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -mod=vendor -o build/server cmd/server/main.go


FROM registry.access.redhat.com/ubi9/ubi-minimal:latest@sha256:66d1fdeeb28ccb47a769750494fddba2b23ddbca7dc3958f67ede3ff1d501b3d

ARG DATA_DIR=/data
RUN mkdir $DATA_DIR && chmod 775 $DATA_DIR

RUN microdnf install -y --disablerepo="*" --enablerepo="ubi-9-*" nmstate-libs nmstate crypto-policies-scripts && \
    microdnf clean all && \
    update-crypto-policies --set DEFAULT:PQ

WORKDIR /
COPY --from=builder /opt/app-root/src/build/manager /usr/local/bin/
COPY --from=builder /opt/app-root/src/build/server /usr/local/bin/
USER 65532:65532
ENV GODEBUG=madvdontneed=1
ENV GOGC=50

ENTRYPOINT ["/usr/local/bin/manager"]
