# Keycloak for staff sign-in (docs/runbooks/edge.md), built the way Keycloak
# recommends for production mode: build-time options are fixed here, so the
# container starts with `start --optimized` and can run on a read-only root.
# The database is dev-file (H2 in a tmpfs): the realm is code
# (mizan-staff-realm.json, imported at every start), not data. DEMO ONLY.
FROM quay.io/keycloak/keycloak:26.8.3@sha256:d4b6ba7b426d96b94d4b47d631d6eaa435c86a4857785491522aec92c51bc222 AS build
ENV KC_DB=dev-file \
    KC_HEALTH_ENABLED=true \
    KC_METRICS_ENABLED=false \
    KC_HTTP_MANAGEMENT_SCHEME=http
RUN /opt/keycloak/bin/kc.sh build

FROM quay.io/keycloak/keycloak:26.8.3@sha256:d4b6ba7b426d96b94d4b47d631d6eaa435c86a4857785491522aec92c51bc222
COPY --from=build /opt/keycloak/ /opt/keycloak/
ENTRYPOINT ["/opt/keycloak/bin/kc.sh"]
