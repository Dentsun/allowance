FROM golang:1.25.4-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY db/ db/
COPY internal/ internal/
RUN CGO_ENABLED=0 go build -trimpath -o /out/gateway ./cmd/gateway

FROM alpine:3.22.2
RUN adduser -D -u 10001 allowance
COPY --from=build /out/gateway /usr/local/bin/gateway
USER allowance
ENV ALLOWANCE_HTTP_HOST=0.0.0.0
EXPOSE 8081
ENTRYPOINT ["gateway"]
