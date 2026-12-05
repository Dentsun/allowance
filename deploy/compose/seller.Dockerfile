FROM golang:1.25.4-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal/ internal/
COPY examples/ examples/
RUN CGO_ENABLED=0 go build -trimpath -o /out/seller ./examples/seller

FROM alpine:3.22.2
RUN adduser -D -u 10001 seller
COPY --from=build /out/seller /usr/local/bin/seller
USER seller
ENV SELLER_HTTP_ADDR=0.0.0.0:8080
EXPOSE 8080
ENTRYPOINT ["seller"]
