package data

import (
	"bytes"
	"encoding/json"
	"slices"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
)

// FundingEvidenceRow описывает ожидаемые и наблюдаемые отклонения одного ряда в UTC.
type FundingEvidenceRow struct {
	Symbol     string      `json:"symbol"`
	Status     string      `json:"status"`
	Reason     string      `json:"reason,omitempty"`
	Expected   []time.Time `json:"expected,omitempty"`
	Missing    []time.Time `json:"missing,omitempty"`
	Unexpected []time.Time `json:"unexpected,omitempty"`
}

// ReadFundingEvidence сверяет сохранённые результаты с событиями уже проверенного frozen manifest.
func ReadFundingEvidence(m ManifestInput, objects map[string][]byte) ([]FundingEvidenceRow, error) {
	var rows []FundingEvidenceRow
	for _, stream := range m.Streams {
		if stream.Kind != "funding" {
			continue
		}
		row := FundingEvidenceRow{Symbol: stream.Symbol, Status: "unknown", Reason: "opaque_coverage_format"}
		if stream.Coverage.Format == DatasetEvidenceFormat {
			var wire datasetEvidenceWire
			raw := objects[stream.Coverage.SHA256]
			if json.Unmarshal(raw, &wire) != nil {
				return nil, ErrDatasetEvidence
			}
			canonical, err := json.Marshal(wire)
			window, ok := manifestRange(m.Range)
			if err != nil || !bytes.Equal(raw, canonical) || wire.Format != DatasetEvidenceFormat || wire.Source != m.Source || !ok || wire.Range != window {
				return nil, ErrDatasetEvidence
			}
			found := false
			for _, item := range wire.Streams {
				if item.Kind != stream.Kind || item.Symbol != stream.Symbol {
					continue
				}
				streamWindow, ok := manifestRange(stream.Range)
				if found || !ok || item.Range != streamWindow || item.Interval != "" || item.ContentSHA256 != stream.Content.SHA256 {
					return nil, ErrDatasetEvidence
				}
				row, err = checkedFundingEvidence(item, objects[stream.Content.SHA256])
				if err != nil {
					return nil, err
				}
				found = true
			}
			if !found {
				return nil, ErrDatasetEvidence
			}
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil, ErrDatasetEvidence
	}
	return rows, nil
}

// checkedFundingEvidence перепроверяет заявленные пропуски и внеплановые события по точным датам ряда.
func checkedFundingEvidence(item streamEvidenceWire, content []byte) (FundingEvidenceRow, error) {
	row := FundingEvidenceRow{Symbol: item.Symbol, Status: item.Status, Reason: item.Reason}
	if item.Status == "unknown" && item.Reason == "expected_funding_schedule_not_supplied" && item.Funding == nil {
		return row, nil
	}
	f := item.Funding
	if item.Status != "compared" || item.Reason != "" || f == nil || f.Missing == nil || f.Unexpected == nil {
		return FundingEvidenceRow{}, ErrDatasetEvidence
	}
	for _, ms := range f.Expected {
		if ms < item.Range.StartMS || ms >= item.Range.EndMS {
			return FundingEvidenceRow{}, ErrDatasetEvidence
		}
		row.Expected = append(row.Expected, time.UnixMilli(ms).UTC())
	}
	input, err := DecodeFundingContent(content)
	if err != nil {
		return FundingEvidenceRow{}, err
	}
	comparison, err := model.CompareFundingCoverage(row.Expected, input.Events)
	if err != nil {
		return FundingEvidenceRow{}, ErrDatasetEvidence
	}
	missing, ok1 := evidenceTimes(comparison.Missing, item.Range)
	unexpected, ok2 := evidenceTimes(comparison.Unexpected, item.Range)
	if !ok1 || !ok2 || !slices.Equal(missing, f.Missing) || !slices.Equal(unexpected, f.Unexpected) {
		return FundingEvidenceRow{}, ErrDatasetEvidence
	}
	row.Missing, row.Unexpected = comparison.Missing, comparison.Unexpected
	return row, nil
}
