The machine-api-migration manager contains controllers responsible for migrating resources between Machine API and Cluster API.

## Conversion defaults

### AWS instance metadata service (IMDS)

When converting from Machine API to Cluster API, the converter sets these values in `AWSMachine.spec.instanceMetadataOptions`.

| Field | Value |
| --- | --- |
| `httpTokens` | Uses `metadataServiceOptions.authentication` from the Machine API AWS provider spec. An omitted value becomes `optional`, which allows both IMDSv1 and IMDSv2. An explicit `Required` becomes `required`, which requires IMDSv2. |
| `httpEndpoint` | `enabled` |
| `httpProtocolIpv6` | `disabled` |
| `instanceMetadataTags` | `disabled` |
| `httpPutResponseHopLimit` | `1` |

The Machine API AWS provider spec represents only the token setting. On conversion back to Machine API, the converter accepts the other four settings when they are unset or match the defaults above, drops them from the result, and rejects non-default values.

### Node deletion timeout

Cluster API defaults `Machine.spec.deletion.nodeDeletionTimeoutSeconds` to `10`. When converting a Cluster API Machine to Machine API, the converter accepts the field when it is unset or set to `10` seconds and omits it from the result. Any other explicit value causes a conversion error.
