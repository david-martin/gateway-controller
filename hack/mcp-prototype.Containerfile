FROM rust:1.96.0-bookworm AS build
RUN apt-get update && apt-get install -y --no-install-recommends cmake \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    --mount=type=cache,target=/usr/local/cargo/git \
    --mount=type=cache,target=/src/target \
    CARGO_NET_GIT_FETCH_WITH_CLI=true CARGO_PROFILE_DEV_DEBUG=0 CARGO_INCREMENTAL=0 \
    cargo +1.96.0 build --locked -p praxis-ai-proxy --bin praxis-ai \
    && cp target/debug/praxis-ai /usr/local/bin/praxis-ai

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libssl3 wget \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /usr/local/bin/praxis-ai /usr/local/bin/praxis-ai
ARG AI_REV
ARG CORE_REV
ARG PPE_REV
LABEL org.opencontainers.image.revision=$AI_REV \
      io.praxis.fixture.core-revision=$CORE_REV \
      io.praxis.fixture.ppe-revision=$PPE_REV
ENTRYPOINT ["/usr/local/bin/praxis-ai"]
