# contracts/

Protobuf contracts, Buf config, conformance files and the error catalogue.

Spec: Dev Plan §2, §1; built by WP-008 (protos), WP-009 (codegen), WP-010 (conformance).

- `proto/guildhall/v1/*.proto`: every service of Dev Plan §2.3 and §2.3.1, stream frames of §2.4.
- `buf.yaml`, `buf.gen.yaml`: lint, breaking-change check, codegen for Go, Swift, Kotlin, C#, TypeScript.
- `errors.md`: every error reason, lower_snake on the wire (R1); aliases in its last table (ADR 0013).
- `coverage/`: `required.txt` lists every method, event, error, enum value, field and frame the spec
  requires; `make contracts-check` runs `buf lint` and fails when one is missing (WP-008, ADRs 0010–0014).
- `conformance/`: recorded event streams plus expected reducer states (JSON).
- Every client and the backend depend on this folder; build it first (Dev Plan §0.1 step 4).
