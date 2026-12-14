# The build stage runs on the builder's own platform and cross-compiles, so only the final stage is per-platform.
FROM --platform=$BUILDPLATFORM golang:1.25.4-bookworm AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY db/ db/
COPY internal/ internal/
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-X main.version=$VERSION" -o /out/ ./cmd/gateway ./cmd/resetdemo ./cmd/runner ./cmd/allowancectl

# One image for every binary the cluster runs (ADR 0059): the CronJobs set command: resetdemo or runner, and the runner's
# hosted scenario is copied in (ADR 0064). The Compose quickstart runs allowancectl from it.
FROM alpine:3.22.2
RUN adduser -D -u 10001 allowance
COPY --from=build /out/gateway /out/resetdemo /out/runner /out/allowancectl /usr/local/bin/
COPY scenarios/demo-hosted.yaml /scenarios/demo-hosted.yaml
USER allowance
ENV ALLOWANCE_HTTP_HOST=0.0.0.0
EXPOSE 8081
ENTRYPOINT ["gateway"]
