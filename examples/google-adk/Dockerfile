# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
# The example ADK agent. Build it from this directory, push it to a registry
# your cluster can pull from, and use the digest the push prints.
#
# python:3.13-slim — pinned by digest; Dependabot bumps via .github/dependabot.yml.
FROM python:3.13-slim@sha256:8ecf205d1da0963036b80808e1d91b2a92c6eb305ecf9e663b5b4934e33d0f1f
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
