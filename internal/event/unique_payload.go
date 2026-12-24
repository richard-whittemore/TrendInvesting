package event

import "encoding/json"

// unmarshalUnique checks every key before decoding any field (ADR 0015).
// The destination must not invoke the same UnmarshalJSON method again.
func unmarshalUnique(raw []byte, what string, dst any) error {
	if err := RefuseDuplicatePayloadKeys(raw, what); err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

// UnmarshalJSON refuses ambiguous account positions snapshot fields (ADR 0015).
func (p *AccountPositionsSnapshotPayload) UnmarshalJSON(raw []byte) error {
	type plain AccountPositionsSnapshotPayload
	return unmarshalUnique(raw, "account positions snapshot payload", (*plain)(p))
}

// UnmarshalJSON refuses ambiguous limit order lifecycle fields (ADR 0015).
func (p *LimitOrderLifecyclePayload) UnmarshalJSON(raw []byte) error {
	type plain LimitOrderLifecyclePayload
	return unmarshalUnique(raw, "limit order lifecycle payload", (*plain)(p))
}

// UnmarshalJSON refuses ambiguous target-weight fill fields (ADR 0015).
func (p *TargetWeightFillPayload) UnmarshalJSON(raw []byte) error {
	type plain TargetWeightFillPayload
	return unmarshalUnique(raw, "target-weight fill payload", (*plain)(p))
}

// UnmarshalJSON refuses ambiguous fill fields (ADR 0015).
func (p *FillPayload) UnmarshalJSON(raw []byte) error {
	type plain FillPayload
	return unmarshalUnique(raw, "fill payload", (*plain)(p))
}

// UnmarshalJSON refuses ambiguous order lifecycle fields (ADR 0015).
func (p *OrderLifecyclePayload) UnmarshalJSON(raw []byte) error {
	type plain OrderLifecyclePayload
	return unmarshalUnique(raw, "order lifecycle payload", (*plain)(p))
}

// UnmarshalJSON refuses ambiguous rebalance clearance fields (ADR 0015).
func (p *RebalanceClearedPayload) UnmarshalJSON(raw []byte) error {
	type plain RebalanceClearedPayload
	return unmarshalUnique(raw, "rebalance clearance payload", (*plain)(p))
}

// UnmarshalJSON refuses ambiguous alert acknowledgement fields (ADR 0015).
func (p *AlertAcknowledgedPayload) UnmarshalJSON(raw []byte) error {
	type plain AlertAcknowledgedPayload
	return unmarshalUnique(raw, "alert acknowledgement payload", (*plain)(p))
}
