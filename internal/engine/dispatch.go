package engine

import (
	"context"
	"slices"
	"sync"

	"github.com/Luo-root/pulse/internal/engine/scheduler"
)

// dispatch 属于一次执行。锁保护领取、位置归还和取消交接，业务始终在锁外运行。
type dispatch struct {
	exec   *Execution
	plan   *dispatchPlan
	mu     sync.Mutex
	queue  scheduler.Queue
	stop   func() bool
	closed bool
	waits  []queuedWait
}

func newDispatch(e *Execution, plan *dispatchPlan) *dispatch {
	size := len(e.graph.nodes)
	d := &dispatch{exec: e, plan: plan, queue: scheduler.New(size, e.lim.capacity())}
	if e.waits != nil {
		d.waits = make([]queuedWait, size)
	}
	return d
}

func (d *dispatch) start() {
	e := d.exec
	var direct []*Node
	e.mu.Lock()
	for i, n := range e.graph.nodes {
		// 切面从等待前开始，挂载无统一输入门，流参与者需要独立的阻塞栈。
		if len(n.aspects) != 0 || n.needsWaitTree() {
			direct = append(direct, n)
			continue
		}
		e.states[i].status = NodeStatusWaiting
		d.queue.Register(i, len(n.requires))
	}
	e.mu.Unlock()

	d.mu.Lock()
	if !d.queue.Empty() {
		// 取消回调与最后一次领取共同拥有一份登记，恰好一方负责归还。
		e.wg.Add(1)
		d.stop = context.AfterFunc(e.ctx, d.cancelPending)
		for name := range e.seeded {
			readers := d.plan.readers(name)
			if !slices.ContainsFunc(readers, d.queue.Pending) {
				continue
			}
			e.slotsMu.Lock()
			s := e.slots[name]
			e.slotsMu.Unlock()
			state, _ := s.snapshot()
			if state == slotPending {
				// In 引用父槽，父槽只通知父执行。一个挂载入口只等一次。
				e.wg.Add(1)
				go d.awaitBinding(name, s)
			} else {
				d.queue.Arrive(readers, state == slotReady)
			}
		}
		d.launch()
		for i := range d.waits {
			d.track(i)
		}
	}
	d.mu.Unlock()
	for _, n := range direct {
		go e.runNode(n, false)
	}
}

func (d *dispatch) awaitBinding(name string, s *slot) {
	defer d.exec.wg.Done()
	_, _ = s.wait(d.exec.ctx)
	if state, _ := s.snapshot(); state != slotPending {
		d.arrive(name, state)
	}
}

func (d *dispatch) arrive(name string, state slotState) {
	readers := d.plan.readers(name)
	if len(readers) == 0 {
		return
	}
	d.mu.Lock()
	if !d.closed {
		d.queue.Arrive(readers, state == slotReady)
		d.launch()
		if d.waits != nil {
			for _, i := range readers {
				d.track(i)
			}
		}
	}
	d.mu.Unlock()
}

// launch 只在有就绪工作且有空位时创建协程。归还位置的协程优先自行领取。
func (d *dispatch) launch() {
	if i, ok := d.take(true); ok {
		d.exec.wg.Add(1)
		go d.work(i, true)
	}
	for {
		i, ok := d.take(false)
		if !ok {
			return
		}
		d.exec.wg.Add(1)
		go d.work(i, false)
	}
}

func (d *dispatch) take(skip bool) (int, bool) {
	if d.closed || d.exec.ctx.Err() != nil {
		return 0, false
	}
	i, ok := d.queue.Take(skip)
	if ok {
		d.endWait(i)
		if d.queue.Empty() && d.stop() {
			d.exec.wg.Done()
		}
	}
	return i, ok
}

func (d *dispatch) work(i int, skip bool) {
	defer d.exec.wg.Done()
	for {
		d.exec.runNode(d.exec.graph.nodes[i], !skip)
		d.mu.Lock()
		d.queue.Release(skip)
		next, ok := d.take(skip)
		d.mu.Unlock()
		if !ok {
			return
		}
		i = next
	}
}

// park 允许暂时让出额度的业务和已离开业务的错误处理等待其他节点。
func (d *dispatch) park() {
	d.mu.Lock()
	d.queue.Release(false)
	d.launch()
	d.mu.Unlock()
}

func (d *dispatch) resume() {
	d.mu.Lock()
	d.queue.Resume()
	d.mu.Unlock()
}

func (d *dispatch) cancelPending() {
	e := d.exec
	defer e.wg.Done()
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	// 此后没有领取者，也不再处理到达。已领取的节点自行收尾。
	for i, n := range e.graph.nodes {
		if d.queue.Pending(i) {
			d.endWait(i)
			e.finishNodeResult(n, &RunCtx{exec: e, node: n}, e.ctx.Err())
			e.wg.Done()
		}
	}
}

type queuedWait struct {
	next int
	end  func()
}

// 跟随 awaitAll 的声明顺序，只在目标变化时切换等待区间。每个输入最多越过一次。
func (d *dispatch) track(i int) {
	if !d.queue.Pending(i) {
		return
	}
	w := &d.waits[i]
	n := d.exec.graph.nodes[i]
	start := w.next
	for w.next < len(n.requires) {
		ref := n.requires[w.next]
		d.exec.slotsMu.Lock()
		s := d.exec.slots[ref.name]
		d.exec.slotsMu.Unlock()
		if s == nil {
			break
		}
		if state, _ := s.snapshot(); state == slotPending {
			break
		}
		w.next++
	}
	if w.end != nil && w.next == start {
		return
	}
	d.endWait(i)
	if w.next < len(n.requires) {
		w.end = d.exec.beginWait(n.id, WaitInput, n.requires[w.next].name)
	} else if d.queue.WaitingQuota(i) {
		w.end = d.exec.beginWait(n.id, WaitQuota, "")
	}
}

func (d *dispatch) endWait(i int) {
	if d.waits != nil && d.waits[i].end != nil {
		d.waits[i].end()
		d.waits[i].end = nil
	}
}
