# The operations console: built with Node, served by unprivileged nginx.
# Build from the repository root:
#   docker build -f deploy/console/Dockerfile -t mizan/console:dev .
# Both base images are pinned by digest. npm ci installs exactly what
# console/package-lock.json lists (with its integrity hashes) and runs no
# install scripts (console/.npmrc).

FROM node:24-alpine@sha256:deb5d6677935319519001805859a80efb24b45a7e9e291f574809f3b938eba6f AS build
WORKDIR /src/console
COPY console/package.json console/package-lock.json console/.npmrc ./
RUN npm ci
COPY console/tsconfig.json ./
COPY console/scripts/ scripts/
COPY console/static/ static/
COPY console/src/ src/
COPY console/test/ test/
RUN npm test && npm run build

FROM nginxinc/nginx-unprivileged@sha256:f5116ed4606f3eb015dd4a8e28cb9b351476dc0ad4bc6e9f93b19cec130cdf03
COPY deploy/console/nginx.conf /etc/nginx/nginx.conf
COPY --from=build /src/console/dist/ /usr/share/nginx/html/
COPY deploy/console/config.json /usr/share/nginx/html/config.json
USER 101
EXPOSE 8080
