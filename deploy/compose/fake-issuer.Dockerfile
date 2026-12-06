FROM golang:1.25.4-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 go build -trimpath -o /out/fakeissuer ./cmd/fakeissuer

FROM alpine:3.22.2
RUN adduser -D -u 10001 fakeissuer
COPY --from=build /out/fakeissuer /usr/local/bin/fakeissuer
USER fakeissuer
ENV ALLOWANCE_FAKE_ISSUER_ADDR=0.0.0.0:8095
EXPOSE 8095
ENTRYPOINT ["fakeissuer"]
