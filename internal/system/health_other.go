//go:build !linux

package system

import (
	"context"
	"time"

	"github.com/koltyakov/control/internal/model"
)

func observeHealth(context.Context) (model.MachineHealth, error) {
	return model.MachineHealth{
		CheckedAt:      time.Now().UTC(),
		BlockedTasks:   model.BlockedTasks{State: model.HealthUnsupported},
		PendingRestart: model.PendingRestart{State: model.HealthUnsupported},
	}, nil
}
