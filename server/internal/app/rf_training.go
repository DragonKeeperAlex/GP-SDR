package app

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// RFFeatureVector is deliberately derived from measured RF/DSP values, not
// transcript text. It is stable enough for a small supervised baseline and
// makes the training/evaluation boundary explicit.
func RFFeatureVector(event TransmissionEvent) []float64 {
	features := []float64{event.FrequencyHz / 1e9, event.BandwidthHz / 1e6, event.SignalDBFS / 100, event.NoiseDBFS / 100}
	if event.Analysis != nil {
		features = append(features, event.Analysis.EstimatedDeviationHz/100000, event.Analysis.AmplitudeVariation, event.Analysis.PhaseClusterScore)
	} else {
		features = append(features, 0, 0, 0)
	}
	return features
}

type RFClassifierModel struct {
	SchemaVersion int                  `json:"schemaVersion"`
	TrainedAt     time.Time            `json:"trainedAt"`
	FeatureNames  []string             `json:"featureNames"`
	Centroids     map[string][]float64 `json:"centroids"`
	Counts        map[string]int       `json:"counts"`
	Seed          int64                `json:"seed"`
}

type RFTrainingReport struct {
	Abstained    int                `json:"abstained"`
	Excluded     int                `json:"excluded"`
	Model        *RFClassifierModel `json:"model,omitempty"`
	Samples      int                `json:"samples"`
	Classes      []string           `json:"classes"`
	TrainCount   int                `json:"trainCount"`
	HeldOutCount int                `json:"heldOutCount"`
	Correct      int                `json:"correct"`
	Accuracy     float64            `json:"accuracy"`
	Note         string             `json:"note,omitempty"`
}

func sortedClassifierClasses(model *RFClassifierModel) []string {
	classes := make([]string, 0, len(model.Centroids))
	for class := range model.Centroids {
		classes = append(classes, class)
	}
	sort.Strings(classes)
	return classes
}

// Samples form connected source groups: a shared audio file can connect an
// IQ-backed sample to an event-only sample. Selecting just one key per sample
// would leak those partially populated aliases into the holdout training set.
func rfSampleGroups(samples []ConfirmedSignalSample) []int {
	parent := make([]int, len(samples))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		if parent[i] != i {
			parent[i] = find(parent[i])
		}
		return parent[i]
	}
	seen := map[string]int{}
	for i, s := range samples {
		for _, pair := range [][2]string{{"iq:", s.IQPath}, {"audio:", s.AudioPath}, {"event:", s.EventID}, {"sample:", s.ID}} {
			if pair[1] == "" {
				continue
			}
			key := pair[0] + pair[1]
			if previous, ok := seen[key]; ok {
				parent[find(i)] = find(previous)
			} else {
				seen[key] = i
			}
		}
	}
	for i := range parent {
		parent[i] = find(i)
	}
	return parent
}
func fitRFClassifier(samples []ConfirmedSignalSample) *RFClassifierModel {
	model := &RFClassifierModel{SchemaVersion: 2, TrainedAt: time.Now().UTC(), Seed: 1, FeatureNames: []string{"frequencyGHz", "bandwidthMHz", "signalDBFS/100", "noiseDBFS/100", "deviation100kHz", "amplitudeVariation", "phaseClusterScore"}, Centroids: map[string][]float64{}, Counts: map[string]int{}}
	for _, s := range samples {
		centroid := model.Centroids[s.Modulation]
		if centroid == nil {
			centroid = make([]float64, 7)
		}
		count := model.Counts[s.Modulation]
		for i, v := range s.RFFeatures {
			centroid[i] = (centroid[i]*float64(count) + v) / float64(count+1)
		}
		model.Centroids[s.Modulation] = centroid
		model.Counts[s.Modulation] = count + 1
	}
	return model
}
func trainRFClassifier(samples []ConfirmedSignalSample) (RFTrainingReport, error) {
	usable := []ConfirmedSignalSample{}
	for _, s := range samples {
		if (s.ReviewStatus != "confirmed" && s.ReviewStatus != "corrected") || len(s.RFFeatures) != 7 || s.ID == "" || s.Modulation == "" || s.Modulation == "UNKNOWN" {
			continue
		}
		valid := true
		for _, v := range s.RFFeatures {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				valid = false
			}
		}
		if valid {
			usable = append(usable, s)
		}
	}
	if len(usable) < 2 {
		return RFTrainingReport{Samples: len(usable), Note: "At least two explicitly confirmed or corrected finite RF samples are required."}, errors.New("not enough reviewed RF samples")
	}
	sort.SliceStable(usable, func(i, j int) bool { return usable[i].ID < usable[j].ID })
	model := fitRFClassifier(usable)
	report := RFTrainingReport{Model: model, Samples: len(usable), Classes: sortedClassifierClasses(model), TrainCount: len(usable), Excluded: len(samples) - len(usable), Note: "Leave-one-source-out evaluation: every sample sharing an IQ file, audio file or event is excluded together. Unseen classes cannot score correct; ties abstain and count as incorrect. Fixed feature units are listed in the model; this is fixture evaluation, not RF acceptance."}
	groups := rfSampleGroups(usable)
	for i, sample := range usable {
		training := []ConfirmedSignalSample{}
		for j, candidate := range usable {
			if groups[j] != groups[i] {
				training = append(training, candidate)
			}
		}
		prediction := nearestRFClass(sample.RFFeatures, fitRFClassifier(training), "", false)
		report.HeldOutCount++
		if prediction == "UNKNOWN" {
			report.Abstained++
		}
		if prediction == sample.Modulation {
			report.Correct++
		}
	}
	report.Accuracy = float64(report.Correct) / float64(report.HeldOutCount)
	return report, nil
}

func nearestRFClass(features []float64, model *RFClassifierModel, excluded string, excludeOne bool) string {
	best, bestDistance := "UNKNOWN", math.MaxFloat64
	for class, centroid := range model.Centroids {
		if excludeOne && class == excluded && model.Counts[class] <= 1 {
			continue
		}
		distance := 0.0
		for i := range features {
			delta := features[i] - centroid[i]
			distance += delta * delta
		}
		if distance == bestDistance {
			best = "UNKNOWN"
		} else if distance < bestDistance {
			best, bestDistance = class, distance
		}
	}
	return best
}

func (l *SignalLearningLibrary) TrainAndSave(dataDirectory string) (RFTrainingReport, error) {
	l.mu.RLock()
	samples := append([]ConfirmedSignalSample(nil), l.samples...)
	l.mu.RUnlock()
	report, err := trainRFClassifier(samples)
	if err != nil {
		return report, err
	}
	data, err := json.MarshalIndent(report.Model, "", "  ")
	if err != nil {
		return report, err
	}
	if err := writeBytesAtomic(filepath.Join(dataDirectory, "Data", "rf-classifier.json"), append(data, '\n')); err != nil {
		return report, err
	}
	return report, nil
}

func loadRFClassifier(dataDirectory string) *RFClassifierModel {
	data, err := os.ReadFile(filepath.Join(dataDirectory, "Data", "rf-classifier.json"))
	if err != nil {
		return nil
	}
	var model RFClassifierModel
	if json.Unmarshal(data, &model) != nil || (model.SchemaVersion != 1 && model.SchemaVersion != 2) || len(model.Centroids) == 0 {
		return nil
	}
	for label, centroid := range model.Centroids {
		if strings.TrimSpace(label) == "" || len(centroid) != 7 || model.Counts[label] < 1 {
			return nil
		}
		for _, value := range centroid {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return nil
			}
		}
	}

	return &model
}

// classifierLabel is intentionally conservative: a trained label is only
// returned when the nearest centroid is sufficiently closer than alternatives.
func classifierLabel(event TransmissionEvent, model *RFClassifierModel) (string, float64) {
	if model == nil || len(model.Centroids) < 2 {
		return "UNKNOWN", 0
	}
	features := RFFeatureVector(event)
	best, second := math.MaxFloat64, math.MaxFloat64
	label := "UNKNOWN"
	for class, centroid := range model.Centroids {
		distance := 0.0
		for i := range features {
			delta := features[i] - centroid[i]
			distance += delta * delta
		}
		if distance < best {
			second, best, label = best, distance, class
		} else if distance < second {
			second = distance
		}
	}
	if label == "UNKNOWN" || best == math.MaxFloat64 {
		return "UNKNOWN", 0
	}
	confidence := 1.0 - best/math.Max(second, 1e-9)
	return strings.ToUpper(label), clamp(confidence, 0, 1)
}

func applyRFClassifier(event TransmissionEvent, base SignalIntelligence, model *RFClassifierModel) SignalIntelligence {
	label, confidence := classifierLabel(event, model)
	if label == "UNKNOWN" || confidence < .55 {
		return base
	}
	result := base
	result.Evidence = append([]string(nil), base.Evidence...)
	result.Evidence = append(result.Evidence, "RF-trained centroid classifier candidate: "+label)
	if result.Modulation == "UNKNOWN" || result.Confidence < confidence {
		result.Modulation, result.Confidence = label, confidence
	}
	result.Engine = result.Engine + " + RF-trained classifier"
	return result
}
