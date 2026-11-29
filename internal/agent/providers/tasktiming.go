package providers

import "time"

// taskLoadRecheck is how often a load-held queue is drained again: a falling
// load average is not an event any process would otherwise react to. It is
// alone in this file so the e2e tests can build loomd with a shorter value
// through a Go -overlay (cmd/loomd/e2e_task_admission_test.go) instead of a
// test switch in the product.
var taskLoadRecheck = 30 * time.Second
