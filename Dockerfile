FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27 AS build
ARG TARGETOS TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X github.com/kyleseneker/refault/internal/cli.Version=$VERSION" -o /refault ./cmd/refault

FROM scratch
COPY --from=build /refault /refault
ENTRYPOINT ["/refault"]
