FROM docker.io/library/golang:1.25-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/sports-store . && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/catalog ./cmd/catalog

FROM gcr.io/distroless/static-debian12:nonroot
# One image, two programs: the web app (default) and the catalog service
# (run with command /catalog).
COPY --from=build /out/sports-store /sports-store
COPY --from=build /out/catalog /catalog
EXPOSE 8080
# Numeric UID (distroless "nonroot") so Kubernetes runAsNonRoot can verify it.
USER 65532:65532
ENTRYPOINT ["/sports-store"]
