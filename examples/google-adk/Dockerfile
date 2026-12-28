# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
# The example ADK agent. Build it from this directory, push it to a registry
# your cluster can pull from, and use the digest the push prints.
#
# python:3.13-slim — pinned by digest; Dependabot bumps via .github/dependabot.yml.
FROM python:3.15-slim@sha256:0f67aa500f18586fe4e9bb124c4431661e28e5254fddab76027fc8b8fc751b8a
WORKDIR /app
# --require-hashes: the whole dependency tree is the one this was tested with.
COPY requirements.txt ./
RUN pip install --no-cache-dir --require-hashes -r requirements.txt
COPY agent.py ./
# The operator runs an agent as non-root on a read-only root filesystem, and the
# kubelet can check a numeric user.
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
USER 65532:65532
ENTRYPOINT ["python", "/app/agent.py"]
