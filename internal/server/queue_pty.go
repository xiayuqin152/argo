package server

import (
	"errors"
	"fmt"
	"slices"
)

var errPTYInFlight = errors.New("终端输入可能已开始，尚未保存完成回执")

// claimPTY commits the no-replay state before any bytes may reach the PTY.
// The existing session queue keeps it away from legacy queue.json readers.
// Only a definite no-input refusal may restore the original queued item.
// q is locked throughout the claim, input and receipt.
func (q *runQueue) claimPTY(run string, it queueItem) (queued bool, err error) {
	before := q.doc.Items
	q.doc.Items = slices.Clone(before)
	queued = indexOf(before, it.ID) >= 0
	claim := q.markUnknown(it, errPTYInFlight)
	if !queued {
		q.doc.Items = append(q.doc.Items, claim)
	}
	if err := q.save(run); err != nil {
		q.doc.Items = before
		err = fmt.Errorf("保存消息投递前状态失败，没有写入：%w", err)
		q.doc.Notice = err.Error()
		return queued, err
	}
	return queued, nil
}

// refusePTY is used only when the attempted input definitely wrote no bytes.
// A failed rollback retains the durable conservative claim in memory as well.
func (q *runQueue) refusePTY(run string, it queueItem, queued bool) error {
	claimed := q.doc.Items
	q.doc.Items = slices.Clone(claimed)
	i := indexOf(q.doc.Items, it.ID)
	if queued {
		q.doc.Items[i] = it
	} else {
		q.doc.Items = slices.Delete(q.doc.Items, i, i+1)
	}
	if err := q.save(run); err != nil {
		q.doc.Items = claimed
		return fmt.Errorf("保存消息未写入回执失败：%w", err)
	}
	return nil
}
