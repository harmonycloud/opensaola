/*
Copyright 2026 The OpenSaola Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package testutil

import (
	"sync"
	"testing"
)

func TestVerifyNoGoroutineLeaks_CleanExit(t *testing.T) {
	before := CaptureGoroutines()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
	}()
	wg.Wait()
	VerifyNoGoroutineLeaks(t, before)
}

func TestFindLeakedGoroutines_DetectsBlockedGoroutine(t *testing.T) {
	before := CaptureGoroutines()
	block := make(chan struct{})
	started := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		close(started)
		<-block
	}()
	<-started

	leaks := FindLeakedGoroutines(before, CaptureGoroutines())
	close(block)
	<-exited

	if len(leaks) == 0 {
		t.Fatal("expected blocked goroutine to be detected as a leak")
	}
	VerifyNoGoroutineLeaks(t, before)
}
