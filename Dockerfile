# The builder runs natively and cross-compiles, so no emulation is needed.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG APP=avaliador
ARG TARGETARCH

RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -tags lambda.norpc \
    -trimpath -ldflags="-s -w" \
    -o /bootstrap ./cmd/${APP}

FROM public.ecr.aws/lambda/provided:al2023

COPY --from=builder /bootstrap /bootstrap

ENTRYPOINT ["/bootstrap"]
