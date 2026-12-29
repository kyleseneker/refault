FROM docker.io/library/golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X github.com/kyleseneker/inseam/internal/cli.Version=$VERSION" -o /inseam ./cmd/inseam

FROM scratch
COPY --from=build /inseam /inseam
ENTRYPOINT ["/inseam"]
