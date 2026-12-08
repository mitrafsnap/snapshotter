/*
   Copyright The containerd Authors.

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

package reader

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"testing"

	digest "github.com/opencontainers/go-digest"
)

type closeCounter struct{ n int }

func (c *closeCounter) Close() error { c.n++; return nil }

// failingFile fails every read, so a test passes only if no chunk is fetched.
type failingFile struct{}

func (failingFile) ChunkEntryForOffset(offset int64) (int64, int64, string, bool) {
	return 0, 0, "", false
}

func (failingFile) ReadAt(p []byte, offset int64) (int, error) {
	return 0, fmt.Errorf("unexpected fetch at offset %d", offset)
}

func chunkDigest(b []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(b))
}

func TestReadPrevious(t *testing.T) {
	const size = 8
	prevData := []byte("aaaaaaaabbbbbbbbcccccccc") // three chunks of the previous version
	gr := &reader{
		verify: true,
		verifier: func(id uint32, d string) (digest.Verifier, error) {
			return digest.Digest(d).Verifier(), nil
		},
	}
	closer := &closeCounter{}
	gr.SetPreviousFile(7, bytes.NewReader(prevData), closer, map[int64]PrevChunk{
		0:  {Size: size, Digest: chunkDigest(prevData[0:8])},
		16: {Size: size, Digest: chunkDigest(prevData[16:24])},
		// A chunk that the diff lists as shared, but with content that does
		// not match its digest: verification has to reject it.
		8: {Size: size, Digest: chunkDigest([]byte("XXXXXXXX"))},
	})

	p := make([]byte, size)
	if !gr.readPrevious(7, 0, size, chunkDigest(prevData[0:8]), p) || !bytes.Equal(p, prevData[0:8]) {
		t.Fatalf("shared chunk at 0 was not reused: %q", p)
	}
	if !gr.readPrevious(7, 16, size, chunkDigest(prevData[16:24]), p) || !bytes.Equal(p, prevData[16:24]) {
		t.Fatalf("shared chunk at 16 was not reused: %q", p)
	}
	if gr.readPrevious(7, 8, size, chunkDigest([]byte("XXXXXXXX")), p) {
		t.Fatalf("chunk with a wrong digest was reused")
	}
	if gr.readPrevious(7, 0, size, chunkDigest([]byte("changed!")), p) {
		t.Fatalf("changed chunk was reused")
	}
	if gr.readPrevious(7, 0, size+1, chunkDigest(prevData[0:8]), make([]byte, size+1)) {
		t.Fatalf("chunk with another size was reused")
	}
	if gr.readPrevious(7, 4, size, chunkDigest(prevData[0:8]), p) {
		t.Fatalf("chunk at an unknown offset was reused")
	}
	if gr.readPrevious(8, 0, size, chunkDigest(prevData[0:8]), p) {
		t.Fatalf("chunk of another file was reused")
	}
	if gr.readPrevious(7, 0, size, "", p) {
		t.Fatalf("chunk without a digest was reused")
	}

	gr.dropPreviousFile(7)
	if closer.n != 1 {
		t.Fatalf("previous file closed %d times, want 1", closer.n)
	}
	if gr.readPrevious(7, 0, size, chunkDigest(prevData[0:8]), p) {
		t.Fatalf("chunk was reused after the previous file was dropped")
	}

	// Replacing and releasing close the registered copies exactly once.
	c1, c2 := &closeCounter{}, &closeCounter{}
	gr.SetPreviousFile(1, bytes.NewReader(prevData), c1, nil)
	gr.SetPreviousFile(1, bytes.NewReader(prevData), c2, nil)
	gr.ReleasePreviousFiles()
	gr.ReleasePreviousFiles()
	if c1.n != 1 || c2.n != 1 {
		t.Fatalf("close counts: got %d and %d, want 1 and 1", c1.n, c2.n)
	}
}

// TestProcessBatchChunksReusesPreviousFile builds a file whose chunks all
// exist in the previous version. The registry reader fails on every call, so
// the test passes only if every chunk comes from the previous copy.
func TestProcessBatchChunksReusesPreviousFile(t *testing.T) {
	const (
		chunkSize   = 4
		totalChunks = 6
	)
	data := []byte("000011112222333344445555")
	shared := map[int64]PrevChunk{}
	var chunks []chunkData
	for i := 0; i < totalChunks; i++ {
		off := int64(i * chunkSize)
		d := chunkDigest(data[off : off+chunkSize])
		shared[off] = PrevChunk{Size: chunkSize, Digest: d}
		chunks = append(chunks, chunkData{offset: off, size: chunkSize, digestStr: d, bufferPos: off})
	}

	gr := &reader{cache: &mockCache{getError: fmt.Errorf("miss")}}
	gr.SetPreviousFile(3, bytes.NewReader(data), io.NopCloser(nil), shared)
	sf := &file{id: 3, fr: failingFile{}, gr: gr}

	buffer := make([]byte, len(data))
	const workers = 2
	for w := 0; w < workers; w++ {
		args := &batchWorkerArgs{workerID: w, chunks: chunks, buffer: buffer, workerCount: workers}
		if err := sf.processBatchChunks(args); err != nil {
			t.Fatalf("worker %d: %v", w, err)
		}
		if len(args.readInfos) != totalChunks/workers {
			t.Fatalf("worker %d read %d chunks, want %d", w, len(args.readInfos), totalChunks/workers)
		}
	}
	if !bytes.Equal(buffer, data) {
		t.Fatalf("assembled %q, want %q", buffer, data)
	}

	// A changed chunk is not in the shared set and has to be fetched, which
	// fails with this registry reader.
	changed := []chunkData{{offset: 0, size: chunkSize, digestStr: chunkDigest([]byte("new!")), bufferPos: 0}}
	args := &batchWorkerArgs{workerID: 0, chunks: changed, buffer: make([]byte, chunkSize), workerCount: 1}
	if err := sf.processBatchChunks(args); err == nil {
		t.Fatalf("changed chunk was not fetched from the registry")
	}
}
