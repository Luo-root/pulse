package scheduler

// Queue 只保存节点下标。未交给队列和已被领取的节点都不再接收到达通知。
// 有输入的节点等所有键到达后按是否有值分队，全跳过可以独立收尾。
type Queue struct {
	missing  []int
	value    []bool
	ready    []int
	skips    []int
	limit    int
	active   int
	skipping bool
	left     int
}

// New 按声明数分配状态，limit 是本执行的正数派发上限。
func New(size, limit int) Queue {
	return Queue{
		missing: make([]int, size), value: make([]bool, size),
		ready: make([]int, 0, size), limit: limit,
	}
}

// Register 在输入到达前登记一个普通节点。计数多留一格区分就绪和已领取。
func (q *Queue) Register(i, inputs int) {
	q.missing[i] = inputs + 1
	q.left++
	if inputs == 0 {
		q.value[i] = true
		q.ready = append(q.ready, i)
	}
}

// Arrive 只在键首次到达时调用。一个生产者的多个键分别计数。
func (q *Queue) Arrive(readers []int, hasValue bool) {
	for _, i := range readers {
		if q.missing[i] == 0 {
			continue
		}
		q.value[i] = q.value[i] || hasValue
		q.missing[i]--
		if q.missing[i] == 1 {
			if q.value[i] {
				q.ready = append(q.ready, i)
			} else {
				q.skips = append(q.skips, i)
			}
		}
	}
}

// Pending 表示尚需派发或由取消路径接管。
func (q *Queue) Pending(i int) bool { return q.missing[i] != 0 }

// WaitingQuota 仅对已就绪且仍在等派发位置的业务节点成立。
func (q *Queue) WaitingQuota(i int) bool { return q.missing[i] == 1 && q.value[i] }

// Empty 表示所有登记的节点都已被领取。
func (q *Queue) Empty() bool { return q.left == 0 }

// Take 为下一个节点占用一个派发位置。全跳过节点共用一个独立位置，
// 使持有全部额度的生产者仍可等到下游传播跳过。
func (q *Queue) Take(skip bool) (int, bool) {
	var i int
	if skip {
		if q.skipping || len(q.skips) == 0 {
			return 0, false
		}
		q.skipping = true
		i, q.skips = q.skips[0], q.skips[1:]
	} else {
		if q.active >= q.limit || len(q.ready) == 0 {
			return 0, false
		}
		q.active++
		i, q.ready = q.ready[0], q.ready[1:]
	}
	q.missing[i] = 0
	q.left--
	return i, true
}

// Release 在本轮工作结束或业务暂时让出额度时归还派发位置。
func (q *Queue) Release(skip bool) {
	if skip {
		q.skipping = false
	} else {
		q.active--
	}
}

// Resume 恢复让出过位置的工作。短时超额由 Take 在后续派发中抵消，
// 实际进入业务的节点数始终由引擎的共享额度表限制。
func (q *Queue) Resume() { q.active++ }
