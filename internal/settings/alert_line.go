package settings

import (
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// The keys of the alert line in config.yaml.
const (
	notifyKey     = "notify"
	minOverallKey = "min_overall"
	topOverallKey = "top_overall"
)

// AlertLine is the two thresholds of the alerts.
type AlertLine struct {
	MinOverall float64 // notify.min_overall: the lowest overall that gets an alert
	TopOverall float64 // notify.top_overall: the lowest overall of a top fit
}

// SetAlertLine returns configText, the text of config.yaml, with the values
// of from replaced by those of to. A value that stays the same is not
// touched, and neither is any other line or comment:
//
//	notify:                   notify:
//	  min_overall: 6.0  # ok    min_overall: 6.5  # ok
//
// A key that the file does not set gets a line of its own. A file it cannot
// change safely is an error that says what to do by hand.
func SetAlertLine(configText string, from, to AlertLine) (string, error) {
	newText := configText
	for _, threshold := range []struct {
		key      string
		from, to float64
	}{
		// The last one first: a new line goes to the top of the block.
		{topOverallKey, from.TopOverall, to.TopOverall},
		{minOverallKey, from.MinOverall, to.MinOverall},
	} {
		if threshold.from == threshold.to {
			continue
		}
		var err error
		newText, err = setNotifyValue(newText, threshold.key, strconv.FormatFloat(threshold.to, 'f', -1, 64))
		if err != nil {
			return "", err
		}
	}

	// The edit worked on the text, so ask YAML whether it did only this.
	if err := checkOnlyAlertLineDiffers(configText, newText); err != nil {
		return "", err
	}
	return newText, nil
}

// setNotifyValue writes value behind notify.<key> in configText.
func setNotifyValue(configText, key, value string) (string, error) {
	root, err := parseFirstDocument(configText)
	if err != nil {
		return "", err
	}
	_, notify := findKey(root, notifyKey)
	if notify == nil {
		if root != nil && root.Style&yaml.FlowStyle != 0 {
			return "", errCannotEdit(key)
		}
		if configText != "" && !strings.HasSuffix(configText, "\n") {
			configText += "\n"
		}
		return configText + notifyKey + ":\n  " + key + ": " + value + "\n", nil
	}

	if _, node := findKey(notify, key); node != nil {
		return replaceValue(configText, node, key, value)
	}
	switch {
	case notify.Kind == yaml.MappingNode && notify.Style&yaml.FlowStyle == 0 && len(notify.Content) > 0:
		// Before the first key of the block, with the same indentation.
		firstKey := notify.Content[0]
		return insertLine(configText, firstKey.Line, strings.Repeat(" ", firstKey.Column-1)+key+": "+value), nil
	case notify.Kind == yaml.ScalarNode && notify.Tag == "!!null" && notify.Value == "" && notify.Anchor == "":
		// "notify:" with nothing but comments below it, like the config.yaml of the repo.
		return insertLine(configText, notify.Line+1, "  "+key+": "+value), nil
	}
	return "", errCannotEdit(key)
}

// replaceValue replaces the plain number at node by value.
func replaceValue(configText string, node *yaml.Node, key, value string) (string, error) {
	lines := strings.Split(configText, "\n")
	if node.Kind != yaml.ScalarNode || node.Line > len(lines) {
		return "", errCannotEdit(key)
	}
	line := []rune(lines[node.Line-1]) // yaml counts columns in characters
	start, oldValue := node.Column-1, []rune(node.Value)
	end := start + len(oldValue)
	if len(oldValue) == 0 || end > len(line) || !slices.Equal(line[start:end], oldValue) {
		return "", errCannotEdit(key) // e.g. with an anchor or in quotes
	}
	lines[node.Line-1] = string(line[:start]) + value + string(line[end:])
	return strings.Join(lines, "\n"), nil
}

// insertLine puts newLine into text so that it becomes the line with this
// number, from 1.
func insertLine(text string, number int, newLine string) string {
	lines := strings.Split(text, "\n")
	if number > len(lines) {
		return text + "\n" + newLine + "\n"
	}
	return strings.Join(slices.Insert(lines, number-1, newLine), "\n")
}

// findKey returns the nodes of key and its value in mapping; nil = not there.
func findKey(mapping *yaml.Node, key string) (keyNode, valueNode *yaml.Node) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i], mapping.Content[i+1]
		}
	}
	return nil, nil
}

// parseFirstDocument returns the top node of the first YAML document in text,
// the one the config reader reads; nil = only comments.
func parseFirstDocument(text string) (*yaml.Node, error) {
	var document yaml.Node
	err := yaml.NewDecoder(strings.NewReader(text)).Decode(&document)
	if errors.Is(err, io.EOF) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the config: %w", err)
	}
	return document.Content[0], nil
}

// checkOnlyAlertLineDiffers returns an error when the two config texts differ
// in more than the two thresholds.
func checkOnlyAlertLineDiffers(oldText, newText string) error {
	var withoutAlertLine [2]map[string]any
	for i, text := range []string{oldText, newText} {
		settings := map[string]any{}
		err := yaml.NewDecoder(strings.NewReader(text)).Decode(&settings)
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("read the config: %w", err)
		}
		if notify, ok := settings[notifyKey].(map[string]any); ok {
			delete(notify, minOverallKey)
			delete(notify, topOverallKey)
			if len(notify) == 0 {
				delete(settings, notifyKey)
			}
		} else if settings[notifyKey] == nil {
			delete(settings, notifyKey) // "notify:" without a value
		}
		withoutAlertLine[i] = settings
	}
	if !reflect.DeepEqual(withoutAlertLine[0], withoutAlertLine[1]) {
		return errors.New("the change would touch other settings of config.yaml: change notify.min_overall and notify.top_overall by hand")
	}
	return nil
}

// errCannotEdit is for a config.yaml written in a way that the page does not
// change.
func errCannotEdit(key string) error {
	return fmt.Errorf("notify.%s cannot be changed here, because of the way config.yaml is written: change it by hand", key)
}
