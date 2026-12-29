# ApiStorm: one static program with the page inside, nothing else in the image.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
RUN apk add --no-cache ca-certificates
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY internal ./internal
COPY web ./web
ARG TARGETOS TARGETARCH VERSION=2.0.0
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags="-s -w -X apistorm/internal/engine.Version=$VERSION" -o /out/usr/bin/apistorm . \
 && mkdir -p /out/data /out/metrics /out/work /out/etc/ssl/certs && mkdir -m 1777 /out/tmp \
 && cp /etc/ssl/certs/ca-certificates.crt /out/etc/ssl/certs/ \
 && chown -R 10001:10001 /out/data /out/metrics /out/work

FROM scratch
COPY --from=build /out /
ENV APISTORM_DOCKER=1 \
    APISTORM_HOST=0.0.0.0 \
    APISTORM_PORT=7070 \
    APISTORM_CB_HOST=0.0.0.0 \
    APISTORM_CB_PORT=7071 \
    APISTORM_DATA=/data
USER 10001:10001
WORKDIR /work
VOLUME ["/data"]
# 7070 page and API, 7071 callbacks, 7100-7110 mock servers and more callback ports, 2775 simulated message centre (SMPP)
EXPOSE 7070 7071 7100-7110 2775
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 CMD ["apistorm", "health"]
ENTRYPOINT ["apistorm"]
CMD ["serve"]
