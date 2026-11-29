# Isolated capture image for the OMP background-work fixtures.
#
# The image holds only the omp binary, the acpdbg binary, the capture-only
# extension, the isolated agent settings, and the steps files. There is no
# checkout, host home directory, or host mount. Build context: this directory
# after run-capture.sh stages the two binaries and the steps files into it.
FROM debian:bookworm-slim

RUN apt-get update \
	&& apt-get install -y --no-install-recommends ca-certificates coreutils procps python3 \
	&& rm -rf /var/lib/apt/lists/*

RUN useradd --create-home --uid 10001 capture
COPY --chmod=0755 omp /usr/local/bin/omp
COPY --chmod=0755 acpdbg /usr/local/bin/acpdbg
COPY kandev-capture.ts overlay.yml /opt/capture/
COPY steps/ /opt/capture/steps/
COPY --chown=capture config.yml /home/capture/agent/config.yml
COPY --chown=capture agents/ /home/capture/agent/agents/

# The workspace is empty; the capture directory is outside it.
RUN install -d -o capture /work /capture /out
USER capture
ENV PI_CODING_AGENT_DIR=/home/capture/agent \
	KANDEV_CAPTURE_DIR=/capture
WORKDIR /work
