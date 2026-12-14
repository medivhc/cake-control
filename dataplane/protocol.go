package dataplane

import (
	"errors"
	"fmt"
	"strings"

	apiv1 "github.com/medivhc/cake-control/api/v1"
)

// ProtoVersion 是 W-11 冻结的数据面控制协议版本。
// 不兼容变更必须升到 2，并由控制面显式拒绝旧版本，见 docs/DESIGN.md §6.4。
const ProtoVersion = apiv1.ProtoVersion

// MaxMessageBytes 是单条 admin JSON 消息的硬上限。
const MaxMessageBytes = 1 << 20

// ErrInvalidRequest 表示控制面自身构造的 ApplyRequest 不合法。
var ErrInvalidRequest = errors.New("dataplane: invalid request")

// Validate 在发起 Apply 前校验冻结字段，避免把空幂等键或代际 0 下发。
func (r ApplyRequest) Validate() error {
	if r.Generation == 0 {
		return fmt.Errorf("%w: generation must be > 0", ErrInvalidRequest)
	}
	if r.ExpectedGeneration != 0 && r.ExpectedGeneration > r.Generation {
		return fmt.Errorf("%w: expected_generation %d is ahead of generation %d",
			ErrInvalidRequest, r.ExpectedGeneration, r.Generation)
	}
	if strings.TrimSpace(r.IdempotencyKey) == "" {
		return fmt.Errorf("%w: idempotency_key is required", ErrInvalidRequest)
	}
	if len(r.IdempotencyKey) > 200 {
		return fmt.Errorf("%w: idempotency_key is too long", ErrInvalidRequest)
	}
	if strings.TrimSpace(r.Config.Link) == "" {
		return fmt.Errorf("%w: config.link is required", ErrInvalidRequest)
	}
	if r.Config.Tuncake == nil && r.Config.Fwdstack == nil {
		return fmt.Errorf("%w: config has neither tuncake nor fwdstack", ErrInvalidRequest)
	}
	return nil
}
