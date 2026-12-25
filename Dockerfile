FROM golang:1.27.4 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=v0.1.0-dev
ARG COMMIT=unknown
ARG DATE=unknown
ENV CGO_ENABLED=0
RUN set -e; for c in wayne wayne-eval; do \
      go build -trimpath -ldflags "-s -w \
        -X github.com/Vasant18/wayne/internal/version.Version=${VERSION} \
        -X github.com/Vasant18/wayne/internal/version.Commit=${COMMIT} \
        -X github.com/Vasant18/wayne/internal/version.Date=${DATE}" \
        -o /out/$c ./cmd/$c; \
    done

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/wayne /out/wayne-eval /usr/local/bin/
USER 65532:65532
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/wayne"]
