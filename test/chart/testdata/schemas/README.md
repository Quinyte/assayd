# Vendored CRD Schemas for kubeconform

This directory contains vendored JSON schemas for CRDs that kubeconform
validates against. Using vendored schemas rather than a remote catalog
ensures reproducibility and pins the exact version tested.

## gateway.networking.k8s.io/gateway_v1.json

**Source:** Gateway API v1.6.0 standard-install.yaml  
**URL:** https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.6.0/standard-install.yaml  
**CRD:** `gateways.gateway.networking.k8s.io`, version `v1`

### Why vendored?

The datreeio/CRDs-catalog tracks the latest Gateway API release. At the time
of this change, that was v1.7.0 EXPERIMENTAL, which accepts `spec.defaultScope`
— a field the v1.6.0 standard CRD does not define. This repository installs
Gateway API v1.6.0 (hack/lib.sh `GWAPI_VERSION`), so the schema must match.

### Regeneration

If GWAPI_VERSION changes, regenerate with:

```bash
# Download the standard-install.yaml for the new version
curl -sL "https://github.com/kubernetes-sigs/gateway-api/releases/download/${GWAPI_VERSION}/standard-install.yaml" \
  -o /tmp/gwapi-standard.yaml

# Extract the Gateway CRD v1 schema and convert to kubeconform format
python3 -c "
import yaml
import json

def add_additional_properties(data, skip=False):
    '''Add additionalProperties: false to objects with properties.'''
    if not isinstance(data, dict):
        return data
    for key, value in list(data.items()):
        if isinstance(value, dict):
            add_additional_properties(value, skip=False)
        elif isinstance(value, list):
            for item in value:
                if isinstance(item, dict):
                    add_additional_properties(item, skip=False)
    if not skip and 'properties' in data and 'additionalProperties' not in data:
        data['additionalProperties'] = False
    return data

with open('/tmp/gwapi-standard.yaml', 'r') as f:
    docs = list(yaml.safe_load_all(f))

for doc in docs:
    if doc and doc.get('kind') == 'CustomResourceDefinition' and \
       doc.get('metadata', {}).get('name') == 'gateways.gateway.networking.k8s.io':
        for version in doc['spec']['versions']:
            if version['name'] == 'v1':
                schema = version['schema']['openAPIV3Schema']
                add_additional_properties(schema, skip=True)
                print(json.dumps(schema, indent=2))
                break
        break
" > test/chart/testdata/schemas/gateway.networking.k8s.io/gateway_v1.json
```

The `add_additional_properties` transform matches kubeconform's
`scripts/openapi2jsonschema.py` behavior: it adds `additionalProperties: false`
to objects with `properties` that don't already define it, skipping the root.
