# Records docs/assets/demo.gif (make demo-gif): VHS (terminal recorder) + what scripts/demo.sh needs.
FROM ghcr.io/charmbracelet/vhs:v0.10.0
# The image's sources say `stable`, which moved from bookworm to trixie: accept the new codename.
# hadolint ignore=DL3008
RUN apt-get update --allow-releaseinfo-change && apt-get install -y --no-install-recommends curl postgresql-client && rm -rf /var/lib/apt/lists/*
