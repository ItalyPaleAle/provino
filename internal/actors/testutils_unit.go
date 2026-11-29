//go:build unit

// This file is only built when the "unit" tag is set

package actors

import (
	"time"
)

// SetTestAlarmsPollInterval makes the host poll for due alarms at the given interval instead of the production one
// Tests in other packages that run a real host need it, because a workflow's deadline and its retries wait on alarms
func (o *NewHostOpts) SetTestAlarmsPollInterval(interval time.Duration) {
	o.alarmsPollInterval = interval
}
