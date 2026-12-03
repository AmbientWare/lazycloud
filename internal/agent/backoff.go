package agent

import "time"

const (
	callRetryFirst = 100 * time.Millisecond
	callRetryLimit = 5 * time.Second
)
