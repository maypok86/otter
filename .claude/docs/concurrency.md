# Concurrency model

Mechanical facts about how otter synchronizes. Audits read this during analysis; it says what
the code does, not whether it is right.

## Locks

Order: `evictionMutex` → hash table bucket lock → singleflight bucket lock. Nothing takes them
in another order.

| Lock | Guards | Taken by |
|---|---|---|
| `cache.evictionMutex` | the eviction policy (queues, sizes, sketch, climber), the timer wheel, `policyWeight`, `queueType`, node `dead` transition | `maintenance` (`performCleanUp`, `scheduleDrainBuffers` and the periodic `cleanUpOnTick` via `TryLock`), `SetMaximum`, `Hottest`/`Coldest`, `WeightedSize`/`GetMaximum` |
| `hashmap` bucket lock (`internal/hashmap/map.go`, inside `Compute`) | the bucket's slots; every write to a key; node value/weight/deadline/refresh time changes, except a read's `ExpireAfterRead` CAS; the `retired` transition | `set`, `doCompute`, `Invalidate`, `commitCall`, `deleteNodeFromMap`, `SetExpiresAfter`, `SetRefreshableAfter`, `cache.startRefresh` (registers a refresh) |
| singleflight bucket lock | in-flight `call`s per key | `startLoad`, `startRefresh`, `deleteCall`, `delete`, `deleteOnRemoval`, `succeed` (from `commitCall`, under the `hashmap` bucket lock) |

`hashmap.Get` takes no lock: it reads bucket slots atomically. Readers therefore see a node
that a writer may be changing or replacing at that moment.

## Node lifecycle

`alive` → `retired` → `dead`, never backwards.

- `retired`: removed from the hash table (`makeRetired`, under the bucket lock).
- `dead`: removed from the policy and the wheel (`makeDead`, under `evictionMutex`).

A node is retired inside the hash table callback, after `OnAtomicDeletion` and before the table
stores its replacement or clears its slot, so a retired node can still be the key's node for a
moment. A listener that calls `runtime.Goexit` leaves the node alive and in the table, still held
by the timer wheel and the policy, which remove it again. Readers that look a
key up treat it as present (`getNode`, `getNodeQuietly`); iterations, which find a node before
they report it, report the key's current node instead (`cache.current`).

A node's **weight is accounted in the policy if and only if the node is linked into a queue**
(`policy.adjustAccounted`). Weighted nodes keep two weights: `weight` (writer's view, atomic,
set under the bucket lock) and `policyWeight` (what the policy accounted, under
`evictionMutex`). `policy.reweigh` reconciles them; it is idempotent and order-independent.

## Node layout (`cmd/generator`)

One header type per feature set (`B`, `BS`, `BSE`, ...): links, deadlines, weight, state, queue
type. Headers do not depend on `K` and `V`, and `node.Node` is a non-generic interface that only
they implement, so the header methods, the deques, the timer wheel and the write-buffer tasks
are compiled once per program rather than per cache type (`policy` depends only on `K`, the
hash table on `K` and the node type). A node is allocated as one of the generic layouts of its
feature set, `{header; key K; value}`, so the header pointer is the node pointer. Nodes with
state (size, weight or expiration) have one layout per variant, recorded in an immutable
`variant` byte of the header:

| Variant | Value | `CanSetValue` |
|---|---|---|
| `Inline` | `value V`, never written after publication | false |
| `Boxed` | `atomic.Pointer[V]` | true |
| `P` | pointer-shaped value in an atomic `unsafe.Pointer` | true |
| `U64` | pointer-free value of ≤ 8 bytes in `atomic.Uint64` | true |
| `Empty` | nothing (zero-size `V`) | true |

Nodes without state (`B`, `BR`) have the `Inline` layout alone and are never updated in place.

The key and the value are reached through `node.Manager[K, V]` (`Key`, `Value`, `SetValue`,
`ValueAndIdentity`) at offsets that `NewManager` takes from the layouts once; the variant is read
from the header at `Kind.variantOffset`. The hash table and the policy read keys directly at
`Manager.KeyOffset()`. `SetValue` on a published node is legal only when `CanSetValue` is true.
`ValueAndIdentity` returns the value with what identifies the stored copy (the box or the
pointer, or the word), so that a reader can tell whether it was replaced in place. Timer wheel
sentinels are bare headers (`Kind.NewSentinel`) without a key or a value: a walk of a bucket
must stop at its sentinel and never read its key.

The policy's queues (`deque.Linked`) and the timer wheel hold raw node pointers and write the
`prev`/`next` and `prevExp`/`nextExp` pairs as `node.Links` at `Kind.LinksOffset()` and
`Kind.ExpLinksOffset()`, without calling the nodes' methods; the header is the first field of
every layout, so its offsets are the node's. Both panic for a Kind without those links. The
eviction loops still walk the queues with `Next` and `Prev`, and the nodes have no expiration
link methods at all.

## Read path

`GetIfPresent` never starts a refresh. Without expiration it calls `hashmap.Get` directly,
without reading the clock. With expiration it reads the clock and calls `getNode`, which
checks `HasExpired` after `hashmap.Get`. Both lookups are lock-free. If the key is absent,
`onLookupMiss` records the miss and resumes pending maintenance. An expired node also counts
as a miss, but `getNode` schedules maintenance to remove it.

On a hit both paths load the value once and call `afterRead`. For bounded caches `afterRead`
offers the node to the lossy read buffer. A full buffer drops the access; it never blocks.

When `withReadExpiry` is set, `getNode` recalculates the deadline before `afterRead`.
`calcExpiresAtAfterRead` passes the loaded value to `ExpireAfterRead`, then tries a CAS on
`expiresAt` unless the entry expired or the node no longer stores that value. The read returns
the value it loaded, so it comes before an in-place update that replaces the value while the
calculator runs, and the update's deadline stands (see `design-decisions.md`). `ExpiryCreating`
and `ExpiryWriting` keep the deadline on reads and skip this step.

## Write path

Every change decided from a key's current value (`set`, `doCompute`, `Invalidate`,
`commitCall`) is a key mutation (`mutation.go`):

1. `mutate` locks the bucket (`hashmap.Compute`), reads the clock and the current node once
   (absent, live or expired) and asks the caller's `decide` for an op: keep, write, invalidate or remove an
   expired entry. Its `origin` (caller, load or refresh) decides which pending calls are
   cancelled and whether a write is a reload.
2. Under the lock, `atomicSet` takes the kind of the write and the cause from the liveness that
   `mutate` decided (design-decisions.md, "A mutation decides whether the entry is live once"),
   and decides between an **in-place update** (old node alive and `CanSetValue`: value,
   weight, deadline and refresh time change on the same node, and `OnAtomicDeletion` runs
   first) and a **replacement** (a new node, the old one retired). A write over an expired
   node that is still in the table and one that moves the deadline earlier are replacements
   (`atomicSet`): until the write stores the new deadline, a reader that loads the old one
   with the new value would decide by the old deadline. The decision, the deletion cause and
   whether reconciliation is needed are returned in the `mutation`.
3. After the lock is released, `publish` (`afterWrite` for a write, `afterDelete` for a
   removal):
   - in place: an access through the read buffer, plus a `reconcileReason` task if the weight
     changed;
   - insert: an `addReason` task; replacement: an `updateReason` task;
   - the completion of a refresh is not an access, since the read that started it was one: in
     place it skips the read buffer (the timer wheel reschedules a deadline that moved later
     when it finds the node unexpired), and its `updateReason` task carries `accessQuiet`, so
     `policy.update` only reorders the node. A write over an expired entry carries `accessReload`
     so the climber counts a miss;
   - `OnDeletion` of the previous value is submitted here on every path, not when maintenance
     replays the task, and before the task is handed to the write buffer, where maintenance
     running on the writer (a caller-runs executor, a full buffer) could evict the new value
     first. The events that writers submit for one key thus reach the executor in the order of
     the mutations, for mutations ordered by happens-before; two goroutines that write a key
     submit after the lock is released, in either order. Maintenance submits only the
     removals it decides itself (evictions, expirations found by the timer wheel). On another
     goroutine it can make one between a write's release of the lock and its submission: a
     node updated in place stays linked, so its eviction or expiration can be reported before
     the value the update replaced. The task is handed off in a `defer`, so a listener, an
     executor or a stats recorder (`RecordEviction` or `RecordExpiration` of a write over an expired entry) that calls
     `runtime.Goexit` does not lose it; `doCompute` records its hit or miss after it publishes. For the same reason, a task always goes before the access (`afterRead` may submit
     a drain), and `removeNode` unlinks a node whose `OnDeletion` exits the goroutine, since the
     walk that would unlink it does not resume.
4. Tasks go to the bounded MPSC write buffer. When it is full, the writer runs
   `performCleanUp` itself under `evictionMutex`, in a `defer`, so that the task is not lost if
   the drain it scheduled exits the goroutine.

User callbacks under the bucket lock: the weigher, `ExpiryCalculator.ExpireAfterCreate/Update`
(and `ExpireAfterRead` when `SetIfAbsent` finds a live entry, unless reads keep the deadline),
the `RefreshCalculator`, `OnAtomicDeletion`, and the `Compute` remapping function (whose panic
is recovered). `OnDeletion` and loaders run on the executor (default `go fn()`); with a
synchronous executor they run inline, possibly under `evictionMutex`.

`SetExpiresAfter` and `SetRefreshableAfter` take the bucket lock: a write reads the deadline and
refresh time before its calculators run and stores the results after them, so a change made
without the lock in that window would be lost. Like a write, they deadlock when called from a
callback that holds the lock of the same bucket.

## Maintenance

`maintenance` (under `evictionMutex`): drain the read buffer (`onAccess`), drain the write
buffer (`runTask`), run the caller's task, expire (`expireNodes`), evict (`evictNodes`), climb.
The caller's task is in neither buffer, so a pass that a panic or `runtime.Goexit` interrupts
before it (a replayed eviction reports to `OnDeletion`) still runs it in its `defer`.
`drainStatus` (`idle`, `required`, `processingToIdle`, `processingToRequired`) decides whether
another drain must be scheduled.

`scheduleDrainBuffers` takes `evictionMutex` with `TryLock` and hands `drainBuffers` to the
executor, which may run it inline or later. Who releases the mutex is decided by `drainToken`:
the scheduler stores a new even value while it holds the mutex, and whoever makes it odd with a
CAS releases the mutex. A drain that runs inline finds the mutex held and the token even, takes
the release over and runs maintenance under the scheduler's lock; the scheduler's own CAS then
fails, and it does not release the mutex a second time. Otherwise the scheduler releases it once
the executor returns, and the drain takes the mutex itself (`TryLock`, or `performCleanUp` if it
is held by then). The token is even only while a scheduler holds the mutex and has not released
it, since the other holders (`performCleanUp`, `CleanUp`, `SetMaximum`) never change it. Each
schedule takes a new value, so a scheduler that resumes late cannot release the mutex of a later
schedule. Only a drain can take over another schedule's release, for example a late async drain
that runs while a newer scheduler holds the mutex, and the mutex is still released once. If the
executor panics, the scheduler releases the mutex unless a drain has taken it over, and leaves
the drain `required`. `drainBuffersFunc` is the method value bound once: taking `c.drainBuffers`
on every schedule would allocate.

The timer wheel (`internal/expiration`) decides where a node is scheduled: `Schedule` puts a live
node in the bucket of its current deadline, moving it if it is already scheduled, and unschedules
a node that is not alive. Because it is idempotent, accesses and writes can reach it out of order:
an access replayed before the node's insertion schedules it early, and the insertion only moves
it. The wheel can then expire the node before the insertion is replayed; the policy's `add` skips
a node that is not alive.

The wheel reads a node's deadline before taking the bucket lock, so `expireNode` re-checks
expiration under the lock (`deleteNodeFromMap(..., removeExpired)`) and returns false for a node
that a writer extended in the meantime; `Advance` then schedules it again.

The eviction policy evicts through the `evict` callback it is built with (`cache.evictNode`). The
cache removes the node from the hash table and the wheel and reports it, and the policy unlinks
the node when the callback returns true; the cache does not call back into the policy during its
walk. The callback returns false for a node whose weight a writer has set to zero in place since
the policy accounted it (`removeForSize`): a zero-weight entry is never evicted for size, and that
must be decided under the bucket lock, atomically with the writer. The node stays linked until its
reweigh task brings the accounted weight to zero.

## Loading and refresh

`group` (`singleflight.go`) owns the lifecycle of a `call`: `Get`/`BulkGet` register one with
`startLoad`, refreshes with `startRefresh`; waiters block on it until it finishes or their own
context is done (`waitContext`). A load that fails after its owner's context is done
(`failedForOwner`) is not shared: a waiter with a live context loads the key again. A caller
whose context is already done registers no load, so these retries meet only loads whose owner
gave up while loading. If a manual
refresh joined it, which happens only under the key's bucket lock (`call.again`), `commitCall`
registers a refresh in the load's place under that lock (`loadAgain.successor`): a write or an
invalidation after the request cancels it, as it would have cancelled the load, and the waiters
that load again join it. `finish` submits it at once, with the first joined refresh's loader, on
a goroutine of its own, where a panic or `runtime.Goexit` of the executor becomes its error; the
refreshes that joined the load report its result (`joinedResult`). As any joined refresh, they
report once `finish` wakes the waiters, before it publishes the write; an owned refresh reports
after. Refreshes run with `context.WithoutCancel`, so their failures are always shared.

Every registered call must reach `doCall`/`doBulkCall`, be adopted or be abandoned. Loaders
are passed in closures, not as method values (the method value of a nil loader panics where
it is taken), and refreshes detach from cancellation inside the call (`WithoutCancel` panics
on a nil context). With expiration, `readForAdoption` reads the clock under the bucket lock
before adopting a value. If the clock panics or calls `runtime.Goexit`, `group.abandonCall`
finishes that load and `bulkLoadOrJoin` abandons the earlier loads it owns. For refreshes,
`group.abandon` handles failure of the executor or of the clock under a later key's bucket
lock in `bulkRefreshKeys`.
`doCall`/`doBulkCall` run the loader with its panics and `runtime.Goexit` caught and end in
`group.finish`, which commits the result through the cache's `commitCall` (a key mutation from a load or refresh), then deletes
the call, wakes its waiters and publishes. `commitCall` writes only if `group.authoritative`
says the call is still the current one for the key. A load writes only over a key without a
live value: a live value was written during the load, and the load returns it to its owner and
waiters, whatever it loaded, so the `Get` is a hit at the commit. A `Get` that owns or joined a
call whose value the cache refuses (`call.refused`: a cancelled load, a refresh that was
cancelled or whose node is gone, or a failed or abandoned refresh of a live value, which keeps
it) does not take that value either: it returns the key's live
value, or loads the key again. A load cancelled by an invalidation may have read the data
source before the change, and `Invalidate` has reported the key absent. Nor does a `Get` that joined a load after its value was
committed and had expired before the `Get` started (`call.expiresAt`): the call stays registered
until `finish` deletes it, after the commit. The call also records the value's node (`call.node`),
whose deadline counts as well: `SetExpiresAfter` or `ExpireAfterRead` can move it earlier while
the call is registered. A write cancels the calls
before a new node is stored (`hashmap.Compute` stores it after the callback), so a load
registered in between is not cancelled, and only this rule keeps it from overwriting the write.
Such a call cannot adopt the old value: its re-check reads the value under the bucket lock
(`readForAdoption`), after the write. A second cancellation once the change was visible used to
cover the time when the re-check read without the lock; it also cancelled loads registered
after the write, which a refresh requested after the write may have joined.
`Invalidate`, `Set` and `Compute` cancel a
pending call for the key; eviction and expiration drop refreshes of an existing
node and calls that have already committed (`deleteOnRemoval`), but not a load in flight or a
refresh of an absent key, which loads it just the same. A committed load stays
registered until `finish` deletes it, and a `Get` that joined it after the removal would return
the removed value; `committed` is set by `commitCall` under the key's bucket lock, which the
removal holds too. A load that adopts a value it finds after winning its call slot reads it
under that lock too (`readForAdoption`) and is marked committed there, for the same reason. A refresh whose base is removed or replaced without cancelling it,
or has expired by the time of the caller's miss, cannot write, so the next call for the key
replaces it instead of joining it (`group.superseded`); a read that finds a node being removed
does not refresh it.
A fake call (a key the bulk loader returned without being asked) has no call for an invalidation
to cancel: it fills only a key without a live value or a call, and only if no key has been
invalidated since its bulk load started (`group.invalidations`).

A refresh must lose to any write that follows its request, and only to those, so three things
hold together:
- refresh calls are registered on the requesting goroutine, before the task goes to the
  executor, under the key's bucket lock, which also reads the call's base: the key's live node,
  nil if absent (`cache.startRefresh` in `refreshKey`, `bulkRefreshKeys`; see `group.abandon`
  above for an executor or clock that fails before the hand-over). A refresh that a read started is not registered if the
  node is fresh by then or the key is gone. A refresh joins only a call started from the same
  base, the node it would refresh, that has not committed (`call.committed`): a call from
  another base, such as a load of a key that has a live value since, cannot be written, so the
  refresh registers a call of its own, which replaces that call; the replaced call still
  completes for its own waiters. A refresh that finds a refresh from its own base joins it
  without taking the lock; one that joins a load takes it (`call.again`);
- writes and invalidations cancel pending calls under the same lock, before the change is
  published (`cancelCalls`, before `OnAtomicDeletion` and `SetValue`). A refresh requested by
  another goroutine during a write waits for the lock and starts from what the write left, and
  a read that saw the new value does not find a call that the write cancelled: joining it would
  discard the refresh. A replacing node is stored only after the callback, which the next point
  covers;
- a call records the node it was started for (`call.base`, nil for a load), and its result is
  written only if that node is still the key's node and has not expired (`isRefreshBase` in
  `group.authoritative`), which covers a replacement or removal published after the write's
  callback returns. A load therefore never writes over a live value.

`isRefreshBase` compares node identity, so it does not see the base updated in place. While a
refresh is registered, only a write from the API changes the base's value in place, and that
write cancels the refresh, or the refresh's own commit. A committed call stays registered until
`finish` deletes it, and a refresh requested after its value is visible does not join it: it
would report that value without reloading it. `committed` is atomic for that check, which the
fast path of `cache.startRefresh` makes without the lock; it is stored under the lock before the
value is published. Loads and refreshes of the key join the registered call, a fake call
writes only when the key has no call of its own, and `SetExpiresAfter`/`SetRefreshableAfter`
change deadlines, not the value. A reload reads the base's value when it starts
(`nodeManager.Value(call.base)`), which is the value its result replaces: a write before the registration
left it, and one after it cancels the refresh.

What a refresh writes is decided by the history of the key since its request, not by its state
at the commit, so the lincheck model splits `Refresh` into a request and a commit and tracks
whether a write or an invalidation came in between.
