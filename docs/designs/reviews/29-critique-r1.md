# Design 29 critique — round 1

**Verdict:** REVISE

## Findings

1. **MAJOR:** The design frames three options but does not pin facts to a kagent release. The card-fetch and OAuth questions are first-order blockers that belong in the scope decision, not open questions.

2. **MAJOR:** Option (a) says "policy only, no gate" but does not state what that means for the roadmap's promise ("It is also meant to gate agents that other runtimes run, such as kagent").

3. **MAJOR:** Option (b) conflates running a BYO image under assayd with interop. The contracts differ (private A2A gRPC + TaskStore vs. card + HTTP+JSON); this is a port, not interop.

4. **MINOR:** The test row asserts HTTP status codes but not a completed A2A task. A `200` from the gateway proves routing, not that the agent answered.

5. **MINOR:** "Three open questions for the owner" mixes scope decisions (gate messaging) with implementation details (card fetch, OAuth). The owner decides scope; implementation follows.

## Recommendation

Rewrite to ONE page (~500 words) that frames an OWNER SCOPE DECISION with release-pinned facts. Drop the spec.runtime option. Present options with a recommendation; record that the owner decides.
