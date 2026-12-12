# Сборка в два этапа: в первом — компилятор Go, во втором — только готовый бинарник.
# Итоговый образ ~15 МБ: без shell, curl и пакетного менеджера, запуск не от root.

FROM golang:1.27-alpine AS build
WORKDIR /src
# Сначала только go.mod/go.sum: слой с зависимостями кэшируется и не качается
# заново, пока они не поменялись.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# CGO_ENABLED=0 — статический бинарник (SQLite-драйвер на чистом Go это позволяет).
# -trimpath -ldflags="-s -w" — без путей сборки и отладочной информации, файл меньше.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/pcpower ./cmd/pcpower \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/pcpower /pcpower
# Папка для базы и прошивок принадлежит пользователю nonroot (uid 65532),
# иначе Docker создаст том от root и сервер не сможет в него писать.
COPY --from=build --chown=65532:65532 /out/data /data
ENV LISTEN=:8080 \
    DB_PATH=/data/pcpower.db \
    FW_DIR=/data/fw \
    TZ=Europe/Moscow
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/pcpower", "healthcheck"]
USER nonroot
ENTRYPOINT ["/pcpower"]
