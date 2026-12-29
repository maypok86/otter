// Copyright (c) 2023 Alexey Mayshev and contributors. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package otter

import "unsafe"

// reason represents the reason for writing the item to the cache.
type reason uint8

const (
	unknownReason reason = iota
	addReason
	deleteReason
	updateReason
	// reconcileReason reports a weight changed by an in-place update, or an expiration time
	// moved earlier by SetExpiresAfter.
	reconcileReason
)

// A task records a write for maintenance. Both nodes share the cache's Kind, so
// runTask can restore their interfaces from the pointers alone.
type task struct {
	n           unsafe.Pointer
	old         unsafe.Pointer
	writeReason reason
	// quiet reports an update that is not an access: the completion of a refresh, whose
	// request was counted by the read that started it.
	quiet bool
}
