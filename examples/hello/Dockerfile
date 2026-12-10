FROM node:22-alpine
WORKDIR /app
COPY server.mjs .
ARG APP_VERSION=dev
ENV APP_VERSION=$APP_VERSION PORT=8080
EXPOSE 8080
USER node
CMD ["node", "server.mjs"]
