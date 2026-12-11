FROM --platform=$BUILDPLATFORM node:26.13.1-alpine3.24@sha256:6bd9ab43c0ec0190ca7b2d193906cb8b7edf6e7f4afa43ddeccd6452710bffb5 AS frontend

RUN apk upgrade --no-cache

WORKDIR /build

COPY scripts/setup-npm.sh ./
RUN sh setup-npm.sh

COPY package.json package-lock.json* ./
RUN npm ci

COPY vite.config.ts tsconfig.json ./
COPY web ./web
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24@sha256:b06f2e2c1335c73a9a528db388690cf5190e2d93d1352bfe962ddd2cfc21b968 AS builder

ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev

ENV GOTOOLCHAIN=local

RUN apk upgrade --no-cache

# 设置工作目录
WORKDIR /build

# 复制go.mod和go.sum
COPY go.mod go.sum ./

# 下载依赖
RUN go mod download

# 复制源代码
COPY . .
COPY --from=frontend /build/public/dist ./public/dist

# 删除可能存在的默认配置文件（避免干扰迁移检测）
RUN rm -f config/config.json config/config.guest.json config/api_key.json config/install.lock

# 编译（原生交叉编译并通过 ldflags 注入版本号）
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w -X easyimage/config.Version=${VERSION}" -o easyimage .

# 最终镜像
FROM alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

# 安装运行时依赖（libwebp-tools 提供 cwebp 命令，用于 WebP 编码）
RUN apk upgrade --no-cache && apk add --no-cache \
    ca-certificates \
    tzdata \
    libwebp-tools \
    && cp /usr/share/zoneinfo/Asia/Shanghai /etc/localtime \
    && echo "Asia/Shanghai" > /etc/timezone

# 设置工作目录
WORKDIR /app

# 从构建阶段复制二进制文件
COPY --from=builder /build/easyimage .

# 复制静态资源
COPY --from=builder /build/public ./public
COPY --from=builder /build/templates ./templates

# 创建必要目录（挂载旧版 PHP config/*.php 到 /app/config 时会在启动时自动迁移并清理）
RUN mkdir -p /app/config /app/i/cache /app/i/suspic /app/i/recycle && \
    mkdir -p /app/admin/logs/upload /app/admin/logs/ipcounts

# 设置权限
RUN chmod +x /app/easyimage

# 暴露端口
EXPOSE 8080

# 启动命令
CMD ["./easyimage"]
