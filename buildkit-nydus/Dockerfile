# The standard BuildKit image cannot make Nydus images, so this one replaces its daemon and adds nydus-image.
# After a change here, give the image a new version in templates/buildkit_job.yaml and testdata/nydus_job.yaml
# in unitune-cli/pkg/k8s.
FROM golang:1.27-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS build
# v0.35.2
ADD https://github.com/moby/buildkit.git#44bd8481ac316b532d5514834d7796cfcd1f4ec6 /src
# The same version runs on the GPU machines, see nodepool-gpu.yaml. BuildKit cannot make the format of Nydus v3.
ADD --checksum=sha256:45cc550c7ed3eb235a1063b25b36e820a5578b3c5875f58a47b4feab74bde1d9 \
    https://github.com/dragonflyoss/nydus/releases/download/v2.4.7/nydus-static-v2.4.7-linux-amd64.tgz /nydus.tgz
RUN tar -xzf /nydus.tgz -C / nydus-static/nydus-image
WORKDIR /src
# As in BuildKit's own Dockerfile, plus nydus
RUN CGO_ENABLED=0 go build -mod=vendor -tags "osusergo netgo static_build seccomp grpcnotrace nydus" \
    -ldflags "-s -w -X github.com/moby/buildkit/version.Version=v0.35.2+nydus" -o /buildkitd ./cmd/buildkitd

FROM moby/buildkit:v0.35.2@sha256:806a47f64ca083ba5729962932a9a5221cce2caf09948e20e671161835091f0c
# Lets this repository's workflow publish to the package
LABEL org.opencontainers.image.source=https://github.com/Cool-fire/unitune
COPY --from=build /buildkitd /nydus-static/nydus-image /usr/bin/
