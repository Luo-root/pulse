# scheduler

Each execution owns one queue. The engine registers ordinary nodes by declaration index and reports the first arrival of each input key to its readers. Nodes whose inputs all skipped have a separate completion lane so a producer can wait for skip propagation while holding a business permit.

The caller serializes queue operations. Claiming work and taking over pending nodes on cancellation use the same lock. Workers run outside the lock and can claim another node after finishing. A managed wait releases its dispatch position temporarily. The execution tree's shared limiter still controls entry back into business code.

[Dispatch](../dispatch.go) · [Queue](queue.go) · [中文](README.md)
