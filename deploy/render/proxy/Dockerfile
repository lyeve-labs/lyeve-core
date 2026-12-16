# The public entry point of a LyEve deployment on Render. It routes the
# engine's two APIs and LyEve Console by path, so one address serves all
# three. ENGINE_HOST, CONSOLE_HOST and PORT come from render.yaml.
FROM caddy:2.11.4-alpine@sha256:6aeddd44c3078b0f9a35206472a11420648a79c184603ef95957d0a20044cb2b
COPY Caddyfile /etc/caddy/Caddyfile
