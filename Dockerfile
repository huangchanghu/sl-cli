# syntax=docker/dockerfile:1
#
# sl-cli MCP 服务镜像：只运行 `sl-cli mcp serve`。
# tools 文件、脚本与 .env 不打进镜像，运行时挂载 ~/.config/sl-cli，用法见 compose.yaml 与 README。

FROM --platform=$BUILDPLATFORM golang:1.25.13-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY pkg ./pkg
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/sl-cli ./cmd/sl-cli

FROM debian:bookworm-slim
# tools 脚本的常用依赖：bash、curl、jq、perl（含 shasum）、column；tini 作为 PID 1 回收孤儿进程
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        bash bsdextrautils ca-certificates curl jq perl tini tzdata \
    && rm -rf /var/lib/apt/lists/*

RUN useradd --create-home --uid 1000 --shell /bin/bash sl \
    && mkdir -p /home/sl/.config/sl-cli /home/sl/.local/state \
    && chown -R sl:sl /home/sl

COPY --from=build /out/sl-cli /usr/local/bin/sl-cli
COPY mcp_tools.example.yaml /usr/share/sl-cli/mcp_tools.example.yaml

USER sl
WORKDIR /home/sl
ENV HOME=/home/sl \
    XDG_STATE_HOME=/home/sl/.local/state \
    LANG=C.UTF-8 \
    TZ=Asia/Shanghai

EXPOSE 8765
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
    CMD curl -fsS http://127.0.0.1:8765/healthz || exit 1

# 容器内必须监听 0.0.0.0，因此 tools 文件必须配置 server.auth.token（否则 E8 拒绝启动）
ENTRYPOINT ["tini", "--", "sl-cli", "mcp", "serve"]
CMD ["--addr", "0.0.0.0:8765"]
