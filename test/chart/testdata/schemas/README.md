# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0

# Vendored CRD Schemas for kubeconform

This directory contains vendored JSON schemas for CRDs that kubeconform
validates against. Using vendored schemas rather than a remote catalog
ensures reproducibility and pins the exact version tested.

## gateway.networking.k8s.io/gateway_v1.json

**Source:** Gateway API v1.7.1 standard-install.yaml  
**URL:** https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.1/standard-install.yaml  
**CRD:** `gateways.gateway.networking.k8s.io`, version `v1`

### Why vendored?

The datreeio/CRDs-catalog tracks the latest Gateway API release. This
repository installs Gateway API v1.7.1 STANDARD (hack/lib.sh `GWAPI_VERSION`). Regenerated from v1.7.1 on 2026-12-24, the file differs from the v1.6.3 one in one description: `status.conditions` now also lists `AddressesAssigned` as a known condition type.
The experimental channel at that version and later standard versions may
accept fields like `spec.defaultScope` that the v1.7.1 standard CRD does
not define. The schema must match what is installed.

### Regeneration

If GWAPI_VERSION changes, regenerate using kubeconform v0.8.0's
`openapi2jsonschema.py` (the same version CI pins):

```bash
# Download the standard-install.yaml for the new version
curl -sL "https://github.com/kubernetes-sigs/gateway-api/releases/download/${GWAPI_VERSION}/standard-install.yaml" \
  -o /tmp/gwapi-standard.yaml

# Fetch kubeconform's converter at the pinned v0.8.0 tag
curl -sL "https://raw.githubusercontent.com/yannh/kubeconform/v0.8.0/scripts/openapi2jsonschema.py" \
  -o /tmp/openapi2jsonschema.py

# Extract the Gateway CRD v1 schema and convert
python3 -c "
import yaml
import json
import sys
sys.path.insert(0, '/tmp')
from openapi2jsonschema import additional_properties

with open('/tmp/gwapi-standard.yaml', 'r') as f:
    docs = list(yaml.safe_load_all(f))

for doc in docs:
    if doc and doc.get('kind') == 'CustomResourceDefinition' and \
       doc.get('metadata', {}).get('name') == 'gateways.gateway.networking.k8s.io':
        for version in doc['spec']['versions']:
            if version['name'] == 'v1':
                schema = version['schema']['openAPIV3Schema']
                # skip=True: don't add additionalProperties to root (kubeconform default)
                additional_properties(schema, skip=True)
                print(json.dumps(schema, indent=2))
                break
        break
" > test/chart/testdata/schemas/gateway.networking.k8s.io/gateway_v1.json
```
