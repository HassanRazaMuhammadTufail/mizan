# One image recipe for every Mizan service:
#   docker build --build-arg SERVICE=ledger -t mizan/ledger:dev .
# Build stage and runtime base are pinned by digest; Dependabot proposes updates.

FROM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
ARG SERVICE=ledger
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/service ./cmd/${SERVICE}

# No shell, no package manager, runs as uid 65532.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG SERVICE=ledger
ARG REVISION=unknown
LABEL org.opencontainers.image.title="mizan-${SERVICE}" \
      org.opencontainers.image.source="https://github.com/HassanRazaMuhammadTufail/mizan" \
      org.opencontainers.image.revision="${REVISION}"
COPY --from=build /out/service /service
USER nonroot:nonroot
EXPOSE 9090 8080
ENTRYPOINT ["/service"]
