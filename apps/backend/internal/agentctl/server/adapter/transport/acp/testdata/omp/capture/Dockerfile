# Isolated capture image for the OMP background-work fixtures.
#
# The image holds only the omp and acpdbg binaries, the capture-only
# extension, the isolated agent settings, and the steps files. There is no
# checkout, host home directory, or host mount. Build context: the directory
# that stage-context.sh fills.
FROM debian:bookworm-slim

RUN apt-get update \
	&& apt-get install -y --no-install-recommends ca-certificates coreutils procps python3 \
	&& rm -rf /var/lib/apt/lists/*

RUN useradd --create-home --uid 10001 capture
COPY --chmod=0755 . /opt/capture/
COPY --chown=capture agents/ /home/capture/agent/agents/

# The workspace is empty; the capture directory is outside it.
RUN install -d -o capture /home/capture/agent /work /capture /out
USER capture
ENV PI_CODING_AGENT_DIR=/home/capture/agent \
	PATH=/opt/capture/bin:/usr/local/bin:/usr/bin:/bin
WORKDIR /work
