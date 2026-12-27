package providers

import "context"

func (TranscriptStamp) Stable() bool                     { return true }
func (TranscriptStamp) WaitStable(context.Context) error { return nil }
