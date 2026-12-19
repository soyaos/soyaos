FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS base
RUN apk --no-cache upgrade && apk add --no-cache nodejs=26.15.1-r0 ca-certificates
RUN test "$(node -v)" = v26.15.1

FROM base AS deps
ADD --checksum=sha256:beb11dbdccf65946d08857ee5f68a0bdeac1dd33e9432c753d4f2b038cdee806 https://registry.npmjs.org/@oven/bun-linux-x64-musl/-/bun-linux-x64-musl-1.4.5.tgz /tmp/bun.tgz
RUN tar -xzf /tmp/bun.tgz -C /usr/local/bin --strip-components=2 package/bin/bun && test "$(bun --version)" = 1.4.5
WORKDIR /opt/video
COPY package.json bun.lock ./
RUN bun install --frozen-lockfile --ignore-scripts

FROM base AS runtime
RUN apk add --no-cache chromium=159.0.8154.58-r0 ffmpeg=9.1-r0 font-inter=4.1-r2 font-noto-cjk=0_git20220127-r1 fontconfig \
    && fc-cache -f && adduser -D -u 1000 -h /workdir comet
# Remotion uses --pdeathsig, which the BusyBox setpriv applet lacks.
RUN apk add --no-cache setpriv=2.42.4-r3 && setpriv --pdeathsig KILL true
COPY --from=deps /opt/video /opt/video
RUN ln -s /opt/video/node_modules /node_modules
ENV PATH="/opt/video/node_modules/.bin:${PATH}" \
    HOME=/workdir PUPPETEER_SKIP_DOWNLOAD=true PUPPETEER_EXECUTABLE_PATH=/usr/bin/chromium
WORKDIR /workdir
COPY --chmod=755 npx /usr/local/bin/npx
USER 1000:1000
ENTRYPOINT ["sleep","infinity"]
