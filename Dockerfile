ARG GO_IMAGE=golang:1.24.2-bookworm
FROM ${GO_IMAGE} AS build
WORKDIR /source
COPY go.mod ./
COPY internal/ ./internal/
COPY cmd/ ./cmd/
RUN GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local CGO_ENABLED=0 go build -trimpath -o /quillspan ./cmd/quillspan

FROM scratch
COPY --from=build /quillspan /quillspan
USER 65532:65532
ENTRYPOINT ["/quillspan"]
