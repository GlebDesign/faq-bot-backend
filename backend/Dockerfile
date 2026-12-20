FROM golang:1.24-alpine AS build
WORKDIR /src
RUN mkdir -m 0700 /api-tmp
COPY backend/go.mod backend/go.sum ./
COPY backend/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /api ./cmd/api && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /migrate ./cmd/migrate

FROM build AS ai-check-build
RUN CGO_ENABLED=0 go build -trimpath -o /ai-check ./cmd/ai-check

FROM scratch AS ai-check
COPY --from=ai-check-build /ai-check /ai-check
USER 65532:65532
ENTRYPOINT ["/ai-check"]

FROM scratch AS api
COPY --from=build /api /api
COPY --from=build /migrate /migrate
COPY --from=build --chown=65532:65532 --chmod=0700 /api-tmp /tmp
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /src/migrations /migrations
ENV MIGRATIONS_PATH=/migrations
USER 65532:65532
ENV APP_ENV=production HTTP_LISTEN_ADDR=:8080
EXPOSE 8080
ENTRYPOINT ["/api"]
