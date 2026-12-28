FROM golang:1.22 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY dataset ./dataset
COPY known ./known
RUN CGO_ENABLED=0 go build -trimpath -ldflags=-s -o /crossplane-doctor .

FROM gcr.io/distroless/static:nonroot
COPY --from=build /crossplane-doctor /crossplane-doctor
ENTRYPOINT ["/crossplane-doctor"]
