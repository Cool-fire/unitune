# After a change here, give the image a new tag in unitune-infra/lib/constructs/k8s/app-guard.ts, start the workflow
# "Publish images" by hand, then put the digest of the new image behind the tag. An old digest keeps the old image.
FROM golang:1.27-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /app-guard .

FROM scratch
# Lets this repository's workflow publish to the package
LABEL org.opencontainers.image.source=https://github.com/Cool-fire/unitune
COPY --from=build /app-guard /app-guard
USER 65532
ENTRYPOINT ["/app-guard"]
