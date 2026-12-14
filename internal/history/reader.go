package history

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/klauspost/compress/zstd"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"yousage/internal/domain"
)

// ParserVersion replays request-level Codex usage and separate one-hour Claude cache writes.
const ParserVersion = 13

type FileRead struct {
	Checkpoint domain.Checkpoint
	Records    []domain.Record
	Tail       []domain.Record
	IsResumed  bool
	Malformed  int
}

func guard(file *os.File, offset int64, length int) (string, error) {
	if length == 0 {
		return "", nil
	}
	data := make([]byte, length)
	if _, err := file.ReadAt(data, offset-int64(length)); err != nil {
		return "", err
	}
	hash := fnv.New32a()
	hash.Write(data)
	return fmt.Sprintf("%08x", hash.Sum32()), nil
}

// ReadTranscript streams selected facts, replaying incomplete EOF independently of committed state.
func ReadTranscript(ctx context.Context, path string, provider domain.Provider, previous domain.Checkpoint) (FileRead, error) {
	result := FileRead{Checkpoint: previous, Records: []domain.Record{}, Tail: []domain.Record{}}
	if !provider.Valid() {
		return result, errors.New("unsupported transcript parser")
	}
	if provider == domain.Antigravity {
		return readAntigravityDatabase(ctx, path, previous)
	}
	file, err := os.Open(path)
	if err != nil {
		return result, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() {
		return result, errors.New("history must be a regular file")
	}
	state, start := InitialCodexState(), int64(0)
	identity := fileIdentity(path)
	result.Checkpoint.FileIdentity = identity
	isCompressed := provider == domain.Codex && strings.HasSuffix(path, ".jsonl.zst")
	if !isCompressed && identity != "" && identity == previous.FileIdentity && previous.ParserVersion == ParserVersion && info.Size() > previous.FileSize && previous.Offset > 0 && previous.GuardLength > 0 {
		actual, err := guard(file, previous.Offset, previous.GuardLength)
		if err == nil && actual == previous.Guard && json.Unmarshal(previous.Reducer, &state) == nil && state.Speed != "" {
			start, result.IsResumed = previous.Offset, true
		}
	}
	if !result.IsResumed {
		state = InitialCodexState()
		state.TranscriptId = strings.TrimSuffix(filepath.Base(path), ".zst")
		state.Claude.TranscriptId = state.TranscriptId
		if provider == domain.Pi {
			state.Pi.TranscriptId = state.TranscriptId
		}
	}
	state.TailMalformedRecords = 0
	result.Checkpoint.Offset = start
	var source io.Reader = io.NewSectionReader(file, start, info.Size()-start)
	if isCompressed {
		decoder, err := zstd.NewReader(source, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(128<<20))
		if err != nil {
			return result, err
		}
		defer decoder.Close()
		source = decoder
	}
	reader := bufio.NewReaderSize(source, 256*1024)
	readBytes := start
	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		stream := &lineStream{reader: reader, ctx: ctx}
		projected, parseError := projectValue(stream, transcriptFields)
		if parseError == nil {
			if _, err := stream.nonspace(); !errors.Is(err, io.EOF) {
				if err != nil {
					parseError = err
				} else {
					parseError = errors.New("extra JSON content")
				}
			}
		}
		if parseError != nil {
			if err := stream.drain(); err != nil {
				return result, err
			}
			if stream.bytes > 1 {
				result.Malformed++
			}
		}
		readBytes += stream.bytes
		lineState := state
		if parseError == nil {
			parsedRecords := []domain.Record{}
			var record *domain.Record
			if provider == domain.Codex {
				parsedRecords = ParseCodexLine(projected, &lineState)
			} else if provider == domain.Pi {
				record = ParsePi(projected, &lineState.Pi)
			} else {
				parsedRecords = ParseClaudeLine(projected, &lineState.Claude)
				for _, parsed := range parsedRecords {
					if parsed.ErrorKind == "" {
						lineState.Model, lineState.SessionId = parsed.Model, parsed.SessionId
					}
				}
			}
			if record != nil {
				parsedRecords = append(parsedRecords, *record)
			}
			for _, record := range parsedRecords {
				if record.ErrorKind != "" {
					continue
				}
				target := &result.Records
				if !stream.hasNewline {
					target = &result.Tail
				}
				// Claude writes every block of a message with its final usage; the last block ends the request.
				if last := len(*target) - 1; provider == domain.Claude && record.DedupeKey != "" && last >= 0 && (*target)[last].DedupeKey == record.DedupeKey {
					(*target)[last] = record
					continue
				}
				*target = append(*target, record)
			}
		}
		if stream.hasNewline {
			state = lineState
			result.Checkpoint.Offset = readBytes
		} else {
			if provider == domain.Codex && lineState.PendingRequest != nil {
				result.Tail = append(result.Tail, *lineState.PendingRequest)
			}
			state.TailMalformedRecords = lineState.MalformedRecords - state.MalformedRecords
			break
		}
	}
	if isCompressed {
		if readBytes == 0 || result.Malformed > 0 {
			return result, errors.New("invalid compressed history")
		}
		result.Checkpoint.Offset = 0
	} else if readBytes != info.Size() {
		return result, errors.New("history changed while reading")
	}
	current, err := os.Stat(path)
	if err != nil {
		return result, err
	}
	if !os.SameFile(info, current) || current.Size() < info.Size() || (current.Size() == info.Size() && !current.ModTime().Equal(info.ModTime())) {
		return result, errors.New("history rewritten while reading")
	}
	result.Checkpoint.Path, result.Checkpoint.FileSize, result.Checkpoint.ModifiedNs, result.Checkpoint.ParserVersion = path, info.Size(), info.ModTime().UnixNano(), ParserVersion
	result.Checkpoint.GuardLength = int(min(64, result.Checkpoint.Offset))
	result.Checkpoint.Guard, err = guard(file, result.Checkpoint.Offset, result.Checkpoint.GuardLength)
	if err != nil {
		return result, err
	}
	result.Checkpoint.Reducer, err = json.Marshal(state)
	if provider == domain.Claude {
		seen := map[string]bool{}
		result.Tail = lastClaudeBlocks(result.Tail, seen)
		result.Records = lastClaudeBlocks(result.Records, seen)
	}
	return result, err
}

// lastClaudeBlocks keeps the final block of each message, including blocks in the replayable EOF tail.
func lastClaudeBlocks(records []domain.Record, seen map[string]bool) []domain.Record {
	output := make([]domain.Record, 0, len(records))
	for index := len(records) - 1; index >= 0; index-- {
		record := records[index]
		if record.DedupeKey != "" {
			if seen[record.DedupeKey] {
				continue
			}
			seen[record.DedupeKey] = true
		}
		output = append(output, record)
	}
	slices.Reverse(output)
	return output
}
