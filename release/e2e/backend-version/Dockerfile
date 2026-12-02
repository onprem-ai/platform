# The control plane's backend image of an e2e test release whose only change
# from the first release is its version: the first release's image with the
# version stamped in, instead of a build of its own. The version is in three
# places, all metadata the backend reads to report itself
# (control_plane/build_version.py reads the installed distribution's version):
# the distribution's dist-info directory name, its METADATA and RECORD, and
# /workspace/pyproject.toml. Built only by release/e2e/run-machine-e2e.sh.
ARG BASE
FROM ${BASE}
ARG FROM_VERSION
ARG FROM_DIST
ARG TO_VERSION
ARG TO_DIST
USER 0
RUN site=/opt/venv/lib/python3.12/site-packages \
    && mv "$site/onprem_ai_control_plane-${FROM_DIST}.dist-info" "$site/onprem_ai_control_plane-${TO_DIST}.dist-info" \
    && sed -i "s/^Version: ${FROM_VERSION}\$/Version: ${TO_VERSION}/" "$site/onprem_ai_control_plane-${TO_DIST}.dist-info/METADATA" \
    && sed -i "s/onprem_ai_control_plane-${FROM_DIST}\.dist-info/onprem_ai_control_plane-${TO_DIST}.dist-info/" "$site/onprem_ai_control_plane-${TO_DIST}.dist-info/RECORD" \
    && sed -i "s/^version = \"${FROM_VERSION}\"\$/version = \"${TO_VERSION}\"/" /workspace/pyproject.toml \
    && grep -qx "Version: ${TO_VERSION}" "$site/onprem_ai_control_plane-${TO_DIST}.dist-info/METADATA" \
    && grep -qx "version = \"${TO_VERSION}\"" /workspace/pyproject.toml
USER 1000:1000
