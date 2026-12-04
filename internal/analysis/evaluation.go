/*
Copyright 2026.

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

package analysis

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
)

const (
	evaluationResultLimit   = 2 * 1024
	evaluationResultVersion = 1
	invalidJobResult        = "InvalidJobResult"
	insufficientSamples     = "InsufficientSamples"
	belowMinimumScore       = "BelowMinimumScore"
)

var pinnedEvaluatorImage = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[a-f0-9]{64}$`)

// ValidatePrePromotionEvaluation verifies the controller-owned evaluation spec
// before any work is scheduled. Runtime data-backed validation of the dataset
// object is performed by the controller.
func ValidatePrePromotionEvaluation(spec *v1alpha1.PrePromotionEvaluationSpec) error {
	if spec == nil {
		return nil
	}
	switch {
	case len(spec.Image) > 512 || !pinnedEvaluatorImage.MatchString(spec.Image):
		return fmt.Errorf("prePromotionEvaluation image must be pinned to a SHA-256 digest")
	case !evaluationVersion.MatchString(spec.Dataset.Version):
		return fmt.Errorf("prePromotionEvaluation requires a valid dataset version")
	case (spec.Dataset.ConfigMap == nil) == (spec.Dataset.PersistentVolumeClaim == nil):
		return fmt.Errorf("prePromotionEvaluation dataset requires exactly one ConfigMap or PVC reference")
	case spec.MinSamples < 1 || spec.MinSamples > 100000:
		return fmt.Errorf("prePromotionEvaluation minSamples must be between 1 and 100000")
	case len(spec.Scores) < 1 || len(spec.Scores) > 8:
		return fmt.Errorf("prePromotionEvaluation requires one to eight score thresholds")
	case !validEvaluationTimeout(spec.ResolvedTimeout()):
		return fmt.Errorf("prePromotionEvaluation timeout must be whole seconds between 1s and 30m")
	}

	dataset := spec.Dataset.ConfigMap
	if dataset == nil {
		dataset = spec.Dataset.PersistentVolumeClaim
	}
	if len(validation.IsDNS1123Subdomain(dataset.Name)) != 0 {
		return fmt.Errorf("prePromotionEvaluation requires a valid dataset object name")
	}
	return validateEvaluationScores(spec.Scores)
}

func validEvaluationTimeout(timeout time.Duration) bool {
	return timeout >= time.Second && timeout <= 30*time.Minute && timeout%time.Second == 0
}

func validateEvaluationScores(scores []v1alpha1.EvaluationScoreThreshold) error {
	names := make(map[string]struct{}, len(scores))
	for _, score := range scores {
		if len(score.Name) > 63 || !evaluationVersion.MatchString(score.Name) {
			return fmt.Errorf("prePromotionEvaluation requires valid score names")
		}
		if _, exists := names[score.Name]; exists {
			return fmt.Errorf("prePromotionEvaluation score %q is duplicated", score.Name)
		}
		names[score.Name] = struct{}{}
		if score.Min.Sign() <= 0 || score.Min.CmpInt64(1) > 0 {
			return fmt.Errorf("prePromotionEvaluation score %q minimum must be greater than zero and at most one", score.Name)
		}
	}
	return nil
}

// EvaluateJobResult checks termination output from a successful evaluator Pod.
// The controller supplies job ownership, the completed time and the expected
// run identity independently of evaluator-controlled output.
func EvaluateJobResult(
	spec *v1alpha1.PrePromotionEvaluationSpec, identity v1alpha1.QualityGateResult, message string,
) v1alpha1.QualityGateResult {
	identity.DatasetVersion = spec.Dataset.Version
	identity.MinimumSamples = spec.MinSamples
	if len(message) >= evaluationResultLimit || len(message) == 0 {
		return qualityVerdict(identity, v1alpha1.VerdictError, invalidJobResult,
			"An evaluator must return a JSON result smaller than 2 KiB")
	}
	document, err := readEvaluationObject(message)
	if err != nil || len(document) != 4 || string(document["version"]) != strconv.Itoa(evaluationResultVersion) ||
		document["runID"] == nil || document["sampleCount"] == nil || document["scores"] == nil {
		return qualityVerdict(identity, v1alpha1.VerdictError, invalidJobResult,
			"An evaluator must return one complete version 1 result without extra or duplicate fields")
	}
	var runID string
	if err := json.Unmarshal(document["runID"], &runID); err != nil || runID == "" || runID != identity.EvaluationRun {
		return qualityVerdict(identity, v1alpha1.VerdictError, "EvaluationIdentityMismatch",
			"The evaluator result does not identify the current run")
	}
	sampleCount, err := strconv.ParseInt(string(document["sampleCount"]), 10, 32)
	if err != nil || sampleCount < 0 {
		return qualityVerdict(identity, v1alpha1.VerdictError, invalidJobResult,
			"The evaluator must report a nonnegative integer sample count")
	}
	scores, failedScore, err := readEvaluationScores(document["scores"], spec.Scores)
	if err != nil {
		return qualityVerdict(identity, v1alpha1.VerdictError, invalidJobResult, err.Error())
	}
	identity.SampleCount = ptr.To(int32(sampleCount))
	identity.Scores = scores
	switch {
	case sampleCount < int64(spec.MinSamples):
		return qualityVerdict(identity, v1alpha1.VerdictInconclusive, insufficientSamples,
			fmt.Sprintf("Quality evaluation scored %d examples, fewer than the required %d", sampleCount, spec.MinSamples))
	case failedScore != "":
		return qualityVerdict(identity, v1alpha1.VerdictFail, belowMinimumScore,
			fmt.Sprintf("Quality score %q is below its required minimum", failedScore))
	default:
		return qualityVerdict(identity, v1alpha1.VerdictPass, "MinimumScoresMet", "The candidate met every required quality score")
	}
}

// readEvaluationObject preserves raw numeric values and rejects duplicate keys
// and trailing JSON. Standard struct unmarshalling would accept both case
// aliases and duplicate keys, which makes ambiguous evidence usable.
func readEvaluationObject(message string) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(strings.NewReader(message))
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') {
		return nil, fmt.Errorf("expected a JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, fmt.Errorf("invalid JSON object key")
		}
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("duplicate JSON object key")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		fields[key] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, fmt.Errorf("expected end of JSON object")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("unexpected trailing JSON")
	}
	return fields, nil
}

func readEvaluationScores(
	document json.RawMessage, thresholds []v1alpha1.EvaluationScoreThreshold,
) (scores []v1alpha1.EvaluationScoreResult, failedScore string, err error) {
	values, err := readEvaluationObject(string(document))
	if err != nil || len(values) != len(thresholds) {
		return nil, "", fmt.Errorf("the evaluator must return exactly the configured score names")
	}
	scores = make([]v1alpha1.EvaluationScoreResult, 0, len(thresholds))
	one := big.NewRat(1, 1)
	for _, threshold := range thresholds {
		raw := string(values[threshold.Name])
		score, ok := parseEvaluationScore(raw)
		if !ok || score.Sign() < 0 || score.Cmp(one) > 0 {
			return nil, "", fmt.Errorf("score %q must be a JSON number between zero and one", threshold.Name)
		}
		minimum, _ := new(big.Rat).SetString(threshold.Min.AsDec().String())
		if score.Cmp(minimum) < 0 && failedScore == "" {
			failedScore = threshold.Name
		}
		scores = append(scores, v1alpha1.EvaluationScoreResult{
			Name: threshold.Name, Score: raw, MinimumScore: threshold.Min.DeepCopy(),
		})
	}
	return scores, failedScore, nil
}

func parseEvaluationScore(raw string) (*big.Rat, bool) {
	if len(raw) == 0 || len(raw) > 64 {
		return nil, false
	}
	// Bound exponent expansion before exact decimal parsing. A short
	// scientific-notation literal can otherwise expand to gigabytes.
	if exponentAt := strings.IndexAny(raw, "eE"); exponentAt >= 0 {
		if _, err := strconv.ParseInt(raw[exponentAt+1:], 10, 16); err != nil {
			return nil, false
		}
	}
	return new(big.Rat).SetString(raw)
}
