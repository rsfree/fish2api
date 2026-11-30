# 服务器版:API + 面板 + 无头 Chrome。
# 容器里的浏览器干两件事:收割网页合成(POST /task)每次要的 reCAPTCHA token,
# 以及用邮箱密码自动登录(token 失效时续期)。
#
# 为什么是官方 Google Chrome 而不是 Alpine 的 chromium:密码登录要过 reCAPTCHA 评分,
# 而 alpine 的 chromium 在无头环境里拿不到 WebGL(评分硬指标),登录必被拒;官方 Chrome
# 自带 SwiftShader,无头也有 WebGL。代价是基础镜像从 alpine 换成 debian-slim,
# 镜像大约多 500MB —— 这是「服务器上也能用密码登录」的必要成本。
FROM golang:1.26.1-alpine AS build
# VERSION 由 CI 传入(git tag 去掉 v 前缀);不带时镜像自报 dev,便于识别人工本地构建。
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /fish2api .

FROM debian:bookworm-slim
# tzdata:页面时区要跟宿主一致;fonts-liberation:无字体时网页渲染不像正常桌面;
# wget:HEALTHCHECK 用。chrome 的 deb 按当前架构选 amd64 / arm64。
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates tzdata wget gnupg fonts-liberation \
 && wget -q -O /tmp/chrome.deb "https://dl.google.com/linux/direct/google-chrome-stable_current_$(dpkg --print-architecture).deb" \
 && apt-get install -y /tmp/chrome.deb \
 && rm -rf /var/lib/apt/lists/* /tmp/chrome.deb
COPY --from=build /fish2api /usr/local/bin/fish2api
ENV HOST=0.0.0.0 PORT=8765 ACCOUNTS_FILE=/data/accounts.json DISABLE_LOGIN=1
WORKDIR /data
EXPOSE 8765
HEALTHCHECK --interval=30s --timeout=5s CMD wget -qO- http://127.0.0.1:8765/health >/dev/null || exit 1
CMD ["fish2api"]
