package ledger

import (
	"fmt"
	"time"
)

// Assignable resolves an explicit selection, rejecting closed or assigned
// requirements. One requirement with several goals must first be split.
func Assignable(l Ledger, ids []string, family string) ([]Item, error) {
	if len(ids) == 0 || len(ids) > 100 {
		return nil, fmt.Errorf("%w：请选择 1–100 项待办", ErrInvalid)
	}
	items := make([]Item, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			return nil, fmt.Errorf("%w：重复的台账项 %s", ErrInvalid, id)
		}
		seen[id] = true
		it := find(&l, id)
		if it == nil {
			return nil, fmt.Errorf("%w：%s", ErrItemNotFound, id)
		}
		if it.Status != StatusOpen && it.Status != StatusDoing {
			return nil, fmt.Errorf("%w：台账 %s 已不是待办，请刷新", ErrInvalid, id)
		}
		if it.Assignment != nil && (family == "" || it.Assignment.Family != family) {
			return nil, fmt.Errorf("%w：台账 %s 已关联任务 %s；多个目标请先拆分", ErrInvalid, id, it.Assignment.Family)
		}
		items = append(items, *it)
	}
	return items, nil
}

// Assign links the selection in one locked write. It never changes the user's
// words or done evidence. Failure leaves the entire selection untouched.
func Assign(run string, ids []string, link Assignment) (Ledger, error) {
	var out Ledger
	if link.Family == "" || link.Execution == "" {
		return out, fmt.Errorf("%w：缺少真实任务回执", ErrInvalid)
	}
	err := withLock(run, func() error {
		l, err := Load(run)
		if err != nil {
			return err
		}
		if _, err := Assignable(l, ids, link.Family); err != nil {
			return err
		}
		for _, id := range ids {
			it := find(&l, id)
			it.Assignment = &Assignment{Family: link.Family, Execution: link.Execution}
			it.Status, it.Updated = StatusDoing, time.Now().UTC()
		}
		if err := save(l); err != nil {
			return err
		}
		out = l
		return nil
	})
	return out, err
}
