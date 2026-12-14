package history

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"yousage/internal/domain"

	_ "modernc.org/sqlite"
)

// antigravityModelIds names the numeric model identities agy stores, for rows that omit a model name.
var antigravityModelIds = map[int64]string{
	246: "gemini-2.5-pro", 312: "gemini-2.5-flash", 313: "gemini-2.5-flash-thinking", 329: "gemini-2.5-flash-thinking", 330: "gemini-2.5-flash-lite",
	281: "claude-sonnet-4", 282: "claude-sonnet-4", 290: "claude-opus-4", 291: "claude-opus-4", 333: "claude-sonnet-4-5", 334: "claude-sonnet-4-5",
	340: "claude-haiku-4-5", 341: "claude-haiku-4-5", 342: "gpt-oss-120b-medium", 1026: "claude-opus-4-6", 1035: "claude-sonnet-4-6",
	1016: "gemini-3.1-pro", 1036: "gemini-3.1-pro", 1037: "gemini-3.1-pro", 1018: "gemini-3-flash-preview", 1084: "gemini-3-flash-preview",
	1047: "gemini-3-flash-preview", 1020: "gemini-3.5-flash-medium", 1021: "gemini-3.1-flash-image", 1050: "gemini-3.1-flash-lite",
	1071: "gemini-3.6-flash-high", 1072: "gemini-3.6-flash-medium", 1073: "gemini-3.6-flash-low", 1132: "gemini-3.5-flash-high",
	1133: "gemini-3.5-flash-high", 1187: "gemini-3.5-flash-extra-low", 1196: "gemini-3.6-flash", 1266: "gemini-3.6-flash",
	1298: "gemini-3.7-flash-high", 1299: "gemini-3.7-flash-medium", 1300: "gemini-3.7-flash-low", 1301: "gemini-3.7-flash-tiered",
	1318: "gemini-3.8-flash-high", 1319: "gemini-3.8-flash-medium", 1320: "gemini-3.8-flash-low", 1322: "gemini-3.8-flash-tiered",
	1402: "claude-opus-5-5", 1417: "gemini-4-argon", 1418: "gemini-4-argon", 1419: "gemini-4-argon", 1427: "gemini-4-carbon",
	1437: "gemini-4-carbon", 1525: "gemini-4-hydrogen", 1526: "gemini-4-hydrogen", 1527: "gemini-4-hydrogen", 1532: "gemini-4-neon",
	1533: "gemini-4-neon", 1537: "gemini-pro-orchestrator-neon", 1667: "gemini-pro-orchestrator", 1669: "gemini-4-hydrogen-orchestrator",
	1681: "gemini-pro-orchestrator-argon",
}

var (
	antigravityConcreteModel = regexp.MustCompile(`^(?:gemini-\d|claude-(?:sonnet|opus|haiku)-\d|gpt-)`)
	antigravityFlashAlias    = regexp.MustCompile(`^gemini-3-flash-(?:agent(?:-[ab])?|[ab])$`)
	antigravityModelSuffix   = regexp.MustCompile(`-(?:extra-low|low|medium|high|tiered|control|thinking|agent|orchestrator|trial|n|r)$`)
	antigravityPlaceholder   = regexp.MustCompile(`^model[_-]`)
	antigravityParenthesis   = regexp.MustCompile(`\s*\(([^)]*)\)\s*$`)
	antigravityWhitespace    = regexp.MustCompile(`\s+`)
	antigravityClaudeName    = regexp.MustCompile(`^claude-(\d+(?:\.\d+)?)-(sonnet|opus|haiku)`)
)

// protoFields maps field numbers to varint values (int64) or length-delimited bytes ([]byte).
type protoFields map[int][]any

// parseProto decodes one protobuf message level, keeping only the allowed field numbers.
func parseProto(data []byte, allowed ...int) (protoFields, error) {
	fields := protoFields{}
	isAllowed := func(number int) bool {
		if len(allowed) == 0 {
			return true
		}
		for _, candidate := range allowed {
			if candidate == number {
				return true
			}
		}
		return false
	}
	position := 0
	varint := func() (uint64, error) {
		var value uint64
		for shift := uint(0); shift < 64; shift += 7 {
			if position >= len(data) {
				return 0, errors.New("truncated protobuf varint")
			}
			current := data[position]
			position++
			value |= uint64(current&0x7f) << shift
			if current < 0x80 {
				return value, nil
			}
		}
		return 0, errors.New("overlong protobuf varint")
	}
	for position < len(data) {
		key, err := varint()
		if err != nil {
			return nil, err
		}
		number, wireType := int(key>>3), key&7
		if number == 0 {
			return nil, errors.New("invalid protobuf field")
		}
		switch wireType {
		case 0:
			value, err := varint()
			if err != nil {
				return nil, err
			}
			if isAllowed(number) && value <= math.MaxInt64 {
				fields[number] = append(fields[number], int64(value))
			}
		case 1, 5, 2:
			length := uint64(8)
			if wireType == 5 {
				length = 4
			} else if wireType == 2 {
				if length, err = varint(); err != nil {
					return nil, err
				}
			}
			if length > uint64(len(data)-position) {
				return nil, errors.New("truncated protobuf field")
			}
			end := position + int(length)
			if wireType == 2 && isAllowed(number) {
				fields[number] = append(fields[number], data[position:end])
			}
			position = end
		default:
			return nil, errors.New("unsupported protobuf wire type")
		}
	}
	return fields, nil
}

func (fields protoFields) number(field int) int64 {
	if values := fields[field]; len(values) > 0 {
		if value, ok := values[0].(int64); ok {
			return value
		}
	}
	return 0
}

func (fields protoFields) bytes(field int) []byte {
	if values := fields[field]; len(values) > 0 {
		if value, ok := values[0].([]byte); ok {
			return value
		}
	}
	return nil
}

// nested decodes an embedded message; a missing field yields an empty message.
func (fields protoFields) nested(field int, allowed ...int) (protoFields, error) {
	data := fields.bytes(field)
	if data == nil {
		return protoFields{}, nil
	}
	return parseProto(data, allowed...)
}

func (fields protoFields) text(field int) string {
	data := fields.bytes(field)
	if data == nil || !utf8.Valid(data) {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// protoTimestamp reads a google.protobuf.Timestamp as milliseconds, or -1 when absent.
func protoTimestamp(fields protoFields) int64 {
	seconds := fields.number(1)
	if seconds <= 0 {
		return -1
	}
	return seconds*1000 + fields.number(2)/1_000_000
}

// antigravityGeneration is one decoded metadata row: its model identity, time and usage messages.
type antigravityGeneration struct {
	model       string
	modelId     int64
	timestampMs int64
	usages      []protoFields
}

// antigravityModelName normalizes display names such as "Claude 4.5 Sonnet (Thinking)".
func antigravityModelName(value string) string {
	if value == "" {
		return ""
	}
	name := antigravityParenthesis.ReplaceAllString(strings.ToLower(value), "-$1")
	name = antigravityWhitespace.ReplaceAllString(name, "-")
	if strings.HasPrefix(name, "claude-") {
		name = strings.ReplaceAll(antigravityClaudeName.ReplaceAllString(name, "claude-$2-$1"), ".", "-")
	}
	return name
}

func isConcreteAntigravityModel(model string) bool {
	return antigravityConcreteModel.MatchString(model) && !antigravityFlashAlias.MatchString(model)
}

// AntigravityRateModel maps agy model variants to the catalog model that prices them.
func AntigravityRateModel(model string) string {
	switch {
	case antigravityFlashAlias.MatchString(model):
		return "gemini-3.5-flash"
	case model == "gemini-3.7-flash-safety-le":
		return "gemini-3.7-flash"
	case model == "gemini-pro-orchestrator-neon":
		return "gemini-4-neon"
	case model == "gemini-pro-orchestrator-argon" || model == "gemini-pro-orchestrator-g1-pro":
		return "gemini-4-argon"
	case model == "gemini-pro-orchestrator":
		return "gemini-4-carbon"
	}
	base := antigravityModelSuffix.ReplaceAllString(model, "")
	if strings.HasPrefix(model, "gemini-") && strings.HasSuffix(model, "-h") {
		base = strings.TrimSuffix(model, "-h")
	}
	if base == "gemini-3-flash" {
		return "gemini-3-flash-preview"
	}
	return base
}

// decodeAntigravityGeneration decodes a gen_metadata row (isStep false) or a steps.metadata row (isStep true).
func decodeAntigravityGeneration(data []byte, isStep bool) (antigravityGeneration, error) {
	var generation antigravityGeneration
	var outer, identity protoFields
	var err error
	if isStep {
		if outer, err = parseProto(data, 1, 8, 9, 24, 28); err != nil {
			return generation, err
		}
		if identity, err = outer.nested(24, 1, 8, 12); err != nil {
			return generation, err
		}
	} else {
		root, err := parseProto(data, 1)
		if err != nil {
			return generation, err
		}
		if root.bytes(1) == nil {
			return generation, errors.New("missing Antigravity generation metadata")
		}
		if outer, err = root.nested(1, 3, 4, 9, 17, 19, 21); err != nil {
			return generation, err
		}
		identity = outer
	}
	usageField, retryField, idField, nameFields := 4, 17, 3, []int{19, 21}
	if isStep {
		usageField, retryField, idField, nameFields = 9, 28, 1, []int{12, 8}
	}
	usageFields := []int{1, 2, 3, 4, 5, 7, 9, 10, 11, 12}
	var primary protoFields
	if data := outer.bytes(usageField); data != nil {
		if primary, err = parseProto(data, usageFields...); err != nil {
			return generation, err
		}
		generation.usages = append(generation.usages, primary)
	}
	for _, value := range outer[retryField] {
		retry, ok := value.([]byte)
		if !ok {
			return generation, errors.New("invalid Antigravity retry metadata")
		}
		attempt, err := parseProto(retry, 2)
		if err != nil {
			return generation, err
		}
		if data := attempt.bytes(2); data != nil {
			usage, err := parseProto(data, usageFields...)
			if err != nil {
				return generation, err
			}
			generation.usages = append(generation.usages, usage)
		}
	}
	names := []string{antigravityModelName(identity.text(nameFields[0])), antigravityModelName(identity.text(nameFields[1]))}
	for _, name := range names {
		if isConcreteAntigravityModel(name) {
			generation.model = name
			break
		}
	}
	if generation.model == "" {
		for _, name := range names {
			if name != "" && !antigravityPlaceholder.MatchString(name) {
				generation.model = name
				break
			}
		}
	}
	generation.modelId = identity.number(idField)
	if generation.modelId == 0 && primary != nil {
		generation.modelId = primary.number(1)
	}
	generation.timestampMs = -1
	if isStep {
		for _, field := range []int{8, 1} {
			instant, err := outer.nested(field, 1, 2)
			if err != nil {
				return generation, err
			}
			if generation.timestampMs = protoTimestamp(instant); generation.timestampMs >= 0 {
				break
			}
		}
	} else {
		wrapper, err := outer.nested(9, 4)
		if err != nil {
			return generation, err
		}
		instant, err := wrapper.nested(4, 1, 2)
		if err != nil {
			return generation, err
		}
		generation.timestampMs = protoTimestamp(instant)
	}
	return generation, nil
}

// antigravityRow is one decoded metadata row with its conversation step index.
type antigravityRow struct {
	index      int64
	generation antigravityGeneration
}

// antigravityCandidate is one usage message before rows that report the same request are merged.
type antigravityCandidate struct {
	record           domain.Record
	modelId          int64
	modelQuality     int
	timestampQuality int
	keys             []string
}

// AntigravityDatabaseStat reports a conversation database's size and change time including its WAL,
// because agy appends to the WAL long before it checkpoints into the main file. An empty WAL is
// ignored: opening the database, even read-only, may create or touch it.
func AntigravityDatabaseStat(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	combined := antigravityDatabaseInfo{FileInfo: info, size: info.Size(), modified: info.ModTime()}
	if wal, err := os.Stat(path + "-wal"); err == nil && wal.Mode().IsRegular() && wal.Size() > 0 {
		combined.size += wal.Size()
		if wal.ModTime().After(combined.modified) {
			combined.modified = wal.ModTime()
		}
	}
	return combined, nil
}

// antigravityDatabaseInfo overrides the size and modification time of a database with its WAL.
type antigravityDatabaseInfo struct {
	os.FileInfo
	size     int64
	modified time.Time
}

func (info antigravityDatabaseInfo) Size() int64        { return info.size }
func (info antigravityDatabaseInfo) ModTime() time.Time { return info.modified }

// readAntigravityDatabase reads every billed request from one agy conversation database.
//
// The database is opened read-only and always read in full; the checkpoint only records the
// combined database and WAL state so unchanged conversations are skipped.
func readAntigravityDatabase(ctx context.Context, path string, previous domain.Checkpoint) (FileRead, error) {
	result := FileRead{Checkpoint: previous, Records: []domain.Record{}, Tail: []domain.Record{}}
	before, err := AntigravityDatabaseStat(path)
	if err != nil {
		return result, err
	}
	if !before.Mode().IsRegular() {
		return result, errors.New("history must be a regular file")
	}
	records, malformed, err := queryAntigravityDatabase(ctx, path, before.ModTime().UnixMilli())
	if err != nil {
		return result, err
	}
	after, err := AntigravityDatabaseStat(path)
	if err != nil {
		return result, err
	}
	if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return result, errors.New("history changed while reading")
	}
	result.Records, result.Malformed = records, malformed
	result.Checkpoint.Path, result.Checkpoint.FileSize, result.Checkpoint.ModifiedNs = path, before.Size(), before.ModTime().UnixNano()
	result.Checkpoint.ParserVersion, result.Checkpoint.FileIdentity = ParserVersion, fileIdentity(path)
	result.Checkpoint.Offset, result.Checkpoint.Guard, result.Checkpoint.GuardLength, result.Checkpoint.Reducer = 0, "", 0, []byte(`{}`)
	return result, nil
}

// queryAntigravityDatabase decodes generation and step metadata into deduplicated usage records.
func queryAntigravityDatabase(ctx context.Context, path string, fallbackMs int64) ([]domain.Record, int, error) {
	uriPath := filepath.ToSlash(path)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	uri := url.URL{Scheme: "file", Path: uriPath, RawQuery: url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(100)", "query_only(1)"}}.Encode()}
	database, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, 0, err
	}
	defer database.Close()
	database.SetMaxOpenConns(1)
	transaction, err := database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer transaction.Rollback()
	tables := map[string]bool{}
	rows, err := transaction.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return nil, 0, err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, 0, err
		}
		tables[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	malformed := 0
	read := func(query string, isStep bool) ([]antigravityRow, error) {
		rows, err := transaction.QueryContext(ctx, query)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		result := []antigravityRow{}
		for rows.Next() {
			var index int64
			var data []byte
			if err := rows.Scan(&index, &data); err != nil {
				return nil, err
			}
			if data == nil {
				continue
			}
			generation, err := decodeAntigravityGeneration(data, isStep)
			if err != nil {
				malformed++
				continue
			}
			result = append(result, antigravityRow{index, generation})
		}
		sort.SliceStable(result, func(first, second int) bool { return result[first].index < result[second].index })
		return result, rows.Err()
	}
	generations, steps := []antigravityRow{}, []antigravityRow{}
	if tables["gen_metadata"] {
		if generations, err = read(`SELECT idx, data FROM gen_metadata ORDER BY rowid`, false); err != nil {
			return nil, 0, err
		}
	}
	if tables["steps"] {
		if steps, err = read(`SELECT idx, metadata FROM steps ORDER BY rowid`, true); err != nil {
			return nil, 0, err
		}
	}
	trajectoryMs := int64(-1)
	if tables["trajectory_metadata_blob"] {
		var data []byte
		if err := transaction.QueryRowContext(ctx, `SELECT data FROM trajectory_metadata_blob LIMIT 1`).Scan(&data); err == nil && data != nil {
			if metadata, err := parseProto(data, 2); err == nil {
				if instant, err := metadata.nested(2, 1, 2); err == nil {
					trajectoryMs = protoTimestamp(instant)
				}
			}
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, 0, err
		}
	}
	sessionId := strings.TrimSuffix(filepath.Base(path), ".db")
	return resolveAntigravityCandidates(antigravityCandidates(sessionId, generations, steps, trajectoryMs, fallbackMs), generations, steps), malformed, nil
}

// antigravityCandidates turns every non-empty usage message into a candidate record.
func antigravityCandidates(sessionId string, generations, steps []antigravityRow, trajectoryMs, fallbackMs int64) []antigravityCandidate {
	byIndex := map[int64]antigravityGeneration{}
	for _, row := range generations {
		byIndex[row.index] = row.generation
	}
	candidates := []antigravityCandidate{}
	for _, group := range []struct {
		kind string
		rows []antigravityRow
	}{{"step", steps}, {"generation", generations}} {
		for rowNumber, row := range group.rows {
			generation := row.generation
			for usageNumber, usage := range generation.usages {
				modelId := usage.number(1)
				if modelId == 0 {
					modelId = generation.modelId
				}
				matches := func(candidate antigravityGeneration) bool { return modelId == 0 || candidate.modelId == modelId }
				model := ""
				if matches(generation) && generation.model != "" {
					model = generation.model
				} else if paired, ok := byIndex[row.index]; group.kind == "step" && ok && matches(paired) {
					model = paired.model
				}
				output := max(usage.number(3), usage.number(9)+usage.number(10))
				totals := domain.Tokens{UncachedInputTokens: usage.number(2), CachedInputTokens: usage.number(5), CacheCreationTokens: usage.number(4), OutputTokens: output, ReasoningTokens: min(output, usage.number(9))}
				if totals.Total() == 0 {
					continue
				}
				keys := []string{}
				for _, field := range []int{11, 12, 7} {
					if value := usage.text(field); value != "" {
						keys = append(keys, "antigravity:"+strconv.Itoa(field)+":"+value)
					}
				}
				candidate := antigravityCandidate{modelId: modelId, keys: keys, timestampQuality: 2}
				instant := generation.timestampMs
				if instant < 0 {
					instant, candidate.timestampQuality = trajectoryMs, 1
					if instant < 0 {
						instant, candidate.timestampQuality = fallbackMs, 0
					}
				}
				if isConcreteAntigravityModel(model) {
					candidate.modelQuality = 4
				} else if model != "" {
					candidate.modelQuality = 1
				}
				dedupeKey := "antigravity:" + sessionId + ":" + group.kind + ":" + strconv.Itoa(rowNumber) + ":" + strconv.Itoa(usageNumber)
				if len(keys) > 0 {
					dedupeKey = keys[0]
				}
				candidate.record = domain.Record{Provider: domain.Antigravity, TimestampMs: instant, Model: model, SessionId: sessionId, ContextId: transcriptContextId(sessionId, 0), Totals: totals, Speed: "standard", DedupeKey: dedupeKey}
				candidates = append(candidates, candidate)
			}
		}
	}
	return candidates
}

// resolveAntigravityCandidates names models and merges candidates that share a request identity.
//
// Merged requests keep the largest count of each token kind, the most specific model and the
// most reliable timestamp, because steps and generation rows report the same request differently.
// ponytail: model identities are learned per conversation; share them across databases if per-file names prove too sparse.
func resolveAntigravityCandidates(candidates []antigravityCandidate, rowGroups ...[]antigravityRow) []domain.Record {
	learned := map[int64]string{}
	conflicted := map[int64]bool{}
	for _, rows := range rowGroups {
		for _, row := range rows {
			generation := row.generation
			if generation.modelId <= 0 || !isConcreteAntigravityModel(generation.model) || conflicted[generation.modelId] {
				continue
			}
			if existing, ok := learned[generation.modelId]; !ok {
				learned[generation.modelId] = generation.model
			} else if existing != generation.model && AntigravityRateModel(existing) != AntigravityRateModel(generation.model) {
				delete(learned, generation.modelId)
				conflicted[generation.modelId] = true
			}
		}
	}
	parents := make([]int, len(candidates))
	owners := map[string]int{}
	find := func(index int) int {
		for parents[index] != index {
			parents[index] = parents[parents[index]]
			index = parents[index]
		}
		return index
	}
	for index := range candidates {
		candidate := &candidates[index]
		parents[index] = index
		model := ""
		if candidate.modelQuality == 4 {
			model = candidate.record.Model
		}
		if model == "" {
			if name, ok := learned[candidate.modelId]; ok {
				model, candidate.modelQuality = name, 3
			} else if name, ok := antigravityModelIds[candidate.modelId]; ok && !conflicted[candidate.modelId] {
				model, candidate.modelQuality = name, 2
			}
		}
		if model == "" {
			model = candidate.record.Model
		}
		if model == "" {
			model = "antigravity-unknown"
			if candidate.modelId > 0 {
				model = "antigravity-model-" + strconv.FormatInt(candidate.modelId, 10)
			}
		}
		candidate.record.Model = model
		for _, key := range candidate.keys {
			if other, ok := owners[key]; ok {
				left, right := find(other), find(index)
				if left != right {
					parents[max(left, right)] = min(left, right)
				}
			}
			owners[key] = index
		}
	}
	merged := map[int]*antigravityCandidate{}
	order := []int{}
	for index := range candidates {
		root := find(index)
		candidate := candidates[index]
		target, ok := merged[root]
		if !ok {
			merged[root] = &candidate
			order = append(order, root)
			continue
		}
		if candidate.modelQuality > target.modelQuality {
			target.record.Model, target.modelQuality = candidate.record.Model, candidate.modelQuality
		}
		if candidate.timestampQuality > target.timestampQuality || candidate.timestampQuality == target.timestampQuality && candidate.record.TimestampMs < target.record.TimestampMs {
			target.record.TimestampMs, target.timestampQuality = candidate.record.TimestampMs, candidate.timestampQuality
		}
		totals, other := &target.record.Totals, candidate.record.Totals
		totals.UncachedInputTokens = max(totals.UncachedInputTokens, other.UncachedInputTokens)
		totals.CachedInputTokens = max(totals.CachedInputTokens, other.CachedInputTokens)
		totals.CacheCreationTokens = max(totals.CacheCreationTokens, other.CacheCreationTokens)
		totals.OutputTokens = max(totals.OutputTokens, other.OutputTokens)
		totals.ReasoningTokens = max(totals.ReasoningTokens, other.ReasoningTokens)
	}
	sort.Ints(order)
	records := make([]domain.Record, 0, len(order))
	for _, root := range order {
		record := merged[root].record
		if rate := AntigravityRateModel(record.Model); rate != record.Model {
			record.RateModel = rate
		}
		records = append(records, record)
	}
	return records
}
