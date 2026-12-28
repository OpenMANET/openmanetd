package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// GetConfigFilePath returns the path of the config file currently in use.
func (c *Config) GetConfigFilePath() string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.v.ConfigFileUsed()
}

// persist makes one change in the config file and in memory. edit changes the
// parsed file, so comments and key order stay, what names the change in an
// error, and values holds the same change by viper key.
//
// Changes follow one another under persistMu. mu is taken only once the file is
// written, so no getter waits for the disk, and it is held for all of values,
// so no getter sees half a change.
func (c *Config) persist(what string, edit func(doc *yaml.Node) error, values map[string]any) error {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()

	filePath := c.GetConfigFilePath()
	if filePath == "" {
		return errors.New("no config file path configured")
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("reading config file: %w", err)
	}

	var doc yaml.Node

	if err = yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("parsing config file: %w", err)
	}

	if err = edit(&doc); err != nil {
		return fmt.Errorf("updating %s: %w", what, err)
	}

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}

	if err = replaceFile(filePath, out, c.rename); err != nil {
		return fmt.Errorf("writing config file: %w", err)
	}

	warn := func() {}
	defer func() { warn() }() // runs once mu is released

	c.mu.Lock()
	defer c.mu.Unlock()

	// Update in-memory state immediately without waiting for fsnotify.
	for key, value := range values {
		c.v.Set(key, value)
	}

	warn = c.reload()

	return nil
}

// PersistChanges updates any keys in the YAML config file and refreshes the
// in-memory config state. changes is a tree as JSON or YAML decodes it: a map
// is a section, and what the section holds beside the given keys stays. Any
// other value, a list included, replaces the old one. It preserves comments and
// key ordering by operating on the yaml.Node tree.
func (c *Config) PersistChanges(changes map[string]any) error {
	values := make(map[string]any)
	flatten(values, "", changes)

	return c.persist("config",
		func(doc *yaml.Node) error { return setChanges(doc, changes) },
		values)
}

// flatten puts the values of the tree changes into values by their viper key.
// A section as a whole is no value: it would hide its other keys in the file.
func flatten(values map[string]any, prefix string, changes map[string]any) {
	for key, value := range changes {
		if section, ok := value.(map[string]any); ok {
			flatten(values, prefix+key+".", section)

			continue
		}

		values[prefix+key] = value
	}
}

// setChanges merges changes into the YAML document.
func setChanges(doc *yaml.Node, changes map[string]any) error {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return errors.New("unexpected YAML structure: expected document node")
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return errors.New("unexpected YAML structure: expected mapping node at root")
	}

	return mergeMapping(root, changes)
}

// mergeMapping merges changes into a mapping node. New keys are added in
// alphabetical order, because a map has none.
func mergeMapping(mapping *yaml.Node, changes map[string]any) error {
	for _, key := range slices.Sorted(maps.Keys(changes)) {
		section, ok := changes[key].(map[string]any)
		if !ok {
			if err := setValue(mapping, key, changes[key]); err != nil {
				return err
			}

			continue
		}

		child, err := findOrCreateMapping(mapping, key)
		if err != nil {
			return err
		}

		if err = mergeMapping(child, section); err != nil {
			return err
		}
	}

	return nil
}

// setValue finds a key in a mapping node and replaces its value, keeping the
// comments beside it. If the key doesn't exist, it creates a new entry.
func setValue(mapping *yaml.Node, key string, value any) error {
	var node yaml.Node
	if err := node.Encode(value); err != nil {
		return fmt.Errorf("config key %q: %w", key, err)
	}

	for i := 0; i < len(mapping.Content)-1; i += 2 {
		if mapping.Content[i].Value == key {
			old := mapping.Content[i+1]
			node.HeadComment, node.LineComment, node.FootComment = old.HeadComment, old.LineComment, old.FootComment
			mapping.Content[i+1] = &node

			// yaml.v3 would write it after the last entry of the list.
			if node.Kind != yaml.ScalarNode {
				commentToKey(mapping, i)
			}

			return nil
		}
	}

	var keyNode yaml.Node

	keyNode.SetString(key)
	mapping.Content = append(mapping.Content, &keyNode, &node)

	return nil
}

// PersistBLOSConfig updates the blos.enable value in the YAML config file
// and refreshes the in-memory config state. It preserves comments and key
// ordering in the YAML file by operating on the yaml.Node tree.
func (c *Config) PersistBLOSConfig(enable bool) error {
	return c.persist("blos.enable",
		func(doc *yaml.Node) error { return setBLOSEnable(doc, enable) },
		map[string]any{"blos.enable": enable})
}

// setBLOSEnable finds or creates the blos.enable key in the YAML document
// node tree and sets its value.
func setBLOSEnable(doc *yaml.Node, enable bool) error {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return fmt.Errorf("unexpected YAML structure: expected document node")
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("unexpected YAML structure: expected mapping node at root")
	}

	// Find or create the "blos" mapping
	blosMapping, err := findOrCreateMapping(root, "blos")
	if err != nil {
		return err
	}

	// Find or create the "enable" key within the blos mapping
	setScalarValue(blosMapping, "enable", fmt.Sprintf("%t", enable))

	return nil
}

// findOrCreateMapping finds a key in a mapping node and returns its value node,
// which is always a mapping. A missing key is created. A key with no value
// becomes an empty mapping in place, keeping its comments: children appended to
// a null node are dropped on marshal. A comment beside the empty value moves to
// the key, because yaml.v3 would write it after the mapping's last entry. A key
// that holds a value or a list is an error, because that is somebody's data.
func findOrCreateMapping(mapping *yaml.Node, key string) (*yaml.Node, error) {
	for i := 0; i < len(mapping.Content)-1; i += 2 {
		if mapping.Content[i].Value != key {
			continue
		}

		value := mapping.Content[i+1]
		if value.Kind == yaml.ScalarNode && value.ShortTag() == "!!null" {
			value.Kind = yaml.MappingNode
			value.Tag = "!!map"
			value.Value = ""
			value.Style = 0

			commentToKey(mapping, i)
		}

		if value.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("config key %q is not a mapping", key)
		}

		return value, nil
	}

	// Key not found; create it
	keyNode := &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   "!!str",
		Value: key,
	}
	valueNode := &yaml.Node{
		Kind: yaml.MappingNode,
		Tag:  "!!map",
	}
	mapping.Content = append(mapping.Content, keyNode, valueNode)

	return valueNode, nil
}

// commentToKey moves the comment beside a value to its key, which is entry i of
// mapping.Content. A value in braces keeps it: a comment after the key would hide
// what follows it.
func commentToKey(mapping *yaml.Node, i int) {
	if mapping.Style&yaml.FlowStyle != 0 {
		return
	}

	key, value := mapping.Content[i], mapping.Content[i+1]
	key.LineComment = strings.TrimSpace(key.LineComment + " " + value.LineComment)
	value.LineComment = ""
}

// setScalarValue finds a key in a mapping node and sets its scalar value.
// If the key doesn't exist, it creates a new entry.
func setScalarValue(mapping *yaml.Node, key string, value string) {
	setScalarWithTag(mapping, key, value, "!!bool")
}

// setScalarWithTag finds a key in a mapping node and sets its scalar value
// with the given YAML tag. If the key doesn't exist, it creates a new entry.
func setScalarWithTag(mapping *yaml.Node, key string, value string, tag string) {
	for i := 0; i < len(mapping.Content)-1; i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content[i+1].Value = value
			mapping.Content[i+1].Tag = tag

			return
		}
	}

	// Key not found; create it
	keyNode := &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   "!!str",
		Value: key,
	}
	valueNode := &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   tag,
		Value: value,
	}
	mapping.Content = append(mapping.Content, keyNode, valueNode)
}

// RoapiSettings are the comms.roapi settings that PersistCommsConfig saves. It
// leaves alone what is nil.
type RoapiSettings struct {
	Enable       *bool
	RequireToken *bool
}

// PersistCommsConfig updates the comms.enable and comms.controlSource values
// and those of roapi, which may be nil, in the YAML config file and refreshes
// the in-memory config state. It preserves comments and key ordering by
// operating on the yaml.Node tree.
func (c *Config) PersistCommsConfig(enable bool, controlSource string, roapi *RoapiSettings) error {
	values := map[string]any{"comms.enable": enable, "comms.controlSource": controlSource}
	saved := make(map[string]bool, 2)

	if roapi != nil && roapi.Enable != nil {
		saved["enable"] = *roapi.Enable
	}

	if roapi != nil && roapi.RequireToken != nil {
		saved["requireToken"] = *roapi.RequireToken
	}

	for key, value := range saved {
		values["comms.roapi."+key] = value
	}

	return c.persist("comms config",
		func(doc *yaml.Node) error { return setCommsConfig(doc, enable, controlSource, saved) },
		values)
}

// setCommsConfig finds or creates the comms section in the YAML document and
// sets the enable and controlSource keys, and those of roapi in its own section.
func setCommsConfig(doc *yaml.Node, enable bool, controlSource string, roapi map[string]bool) error {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return fmt.Errorf("unexpected YAML structure: expected document node")
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("unexpected YAML structure: expected mapping node at root")
	}

	commsMapping, err := findOrCreateMapping(root, "comms")
	if err != nil {
		return err
	}

	setScalarValue(commsMapping, "enable", fmt.Sprintf("%t", enable))
	setScalarWithTag(commsMapping, "controlSource", controlSource, "!!str")

	if len(roapi) == 0 {
		return nil
	}

	roapiMapping, err := findOrCreateMapping(commsMapping, "roapi")
	if err != nil {
		return err
	}

	for _, key := range slices.Sorted(maps.Keys(roapi)) {
		setScalarValue(roapiMapping, key, strconv.FormatBool(roapi[key]))
	}

	return nil
}

// PersistCommsRoapiTalkgroup updates comms.roapi.talkgroup in the YAML config
// file and refreshes the in-memory config state. It preserves comments and key
// ordering by operating on the yaml.Node tree.
func (c *Config) PersistCommsRoapiTalkgroup(talkgroup int) error {
	return c.persist("comms.roapi config",
		func(doc *yaml.Node) error { return setCommsRoapiTalkgroup(doc, talkgroup) },
		map[string]any{"comms.roapi.talkgroup": talkgroup})
}

// setCommsRoapiTalkgroup finds or creates the comms.roapi mapping in the YAML
// document node tree and sets the talkgroup key.
func setCommsRoapiTalkgroup(doc *yaml.Node, talkgroup int) error {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return errors.New("unexpected YAML structure: expected document node")
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return errors.New("unexpected YAML structure: expected mapping node at root")
	}

	commsMapping, err := findOrCreateMapping(root, "comms")
	if err != nil {
		return err
	}

	roapiMapping, err := findOrCreateMapping(commsMapping, "roapi")
	if err != nil {
		return err
	}

	setScalarWithTag(roapiMapping, "talkgroup", strconv.Itoa(talkgroup), "!!int")

	return nil
}

// PersistCommsAudio updates the provided comms.audio.* values in the YAML
// config file and refreshes the in-memory config state. Nil fields are
// not written. It preserves comments and key ordering by operating on the
// yaml.Node tree.
func (c *Config) PersistCommsAudio(speakerVolume, micVolume *int, agc *bool) error {
	values := make(map[string]any, 3)

	if speakerVolume != nil {
		values["comms.audio.speakerVolume"] = *speakerVolume
	}

	if micVolume != nil {
		values["comms.audio.micVolume"] = *micVolume
	}

	if agc != nil {
		values["comms.audio.agc"] = *agc
	}

	return c.persist("comms.audio config",
		func(doc *yaml.Node) error { return setCommsAudio(doc, speakerVolume, micVolume, agc) },
		values)
}

// setCommsAudio finds or creates the comms.audio mapping in the YAML
// document node tree and sets the provided values.
func setCommsAudio(doc *yaml.Node, speakerVolume, micVolume *int, agc *bool) error {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return fmt.Errorf("unexpected YAML structure: expected document node")
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("unexpected YAML structure: expected mapping node at root")
	}

	commsMapping, err := findOrCreateMapping(root, "comms")
	if err != nil {
		return err
	}

	audioMapping, err := findOrCreateMapping(commsMapping, "audio")
	if err != nil {
		return err
	}

	if speakerVolume != nil {
		setScalarWithTag(audioMapping, "speakerVolume", strconv.Itoa(*speakerVolume), "!!int")
	}

	if micVolume != nil {
		setScalarWithTag(audioMapping, "micVolume", strconv.Itoa(*micVolume), "!!int")
	}

	if agc != nil {
		setScalarWithTag(audioMapping, "agc", fmt.Sprintf("%t", *agc), "!!bool")
	}

	return nil
}

// PersistCommsLinkAlerts updates the provided comms.linkAlerts.* values in
// the YAML config file and refreshes the in-memory config state. Nil fields
// are not written. restoredAfter is stored as whole seconds. It preserves
// comments and key ordering by operating on the yaml.Node tree.
func (c *Config) PersistCommsLinkAlerts(noPeersBlock, restoredTone *bool, restoredAfter *time.Duration) error {
	values := make(map[string]any, 3)

	if noPeersBlock != nil {
		values["comms.linkAlerts.noPeersBlock"] = *noPeersBlock
	}

	if restoredTone != nil {
		values["comms.linkAlerts.restoredTone"] = *restoredTone
	}

	if restoredAfter != nil {
		// Normalize once so the file always equals the effective value: round to
		// whole seconds, then clamp to the supported range.
		norm := clampDuration(restoredAfter.Round(time.Second),
			CommsLinkAlertsRestoredAfterMin, CommsLinkAlertsRestoredAfterMax)
		restoredAfter = &norm
		values["comms.linkAlerts.restoredAfterSeconds"] = int(norm.Seconds())
	}

	return c.persist("comms.linkAlerts config",
		func(doc *yaml.Node) error { return setCommsLinkAlerts(doc, noPeersBlock, restoredTone, restoredAfter) },
		values)
}

// setCommsLinkAlerts finds or creates the comms.linkAlerts mapping in the
// YAML document node tree and sets the provided values.
func setCommsLinkAlerts(doc *yaml.Node, noPeersBlock, restoredTone *bool, restoredAfter *time.Duration) error {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return errors.New("unexpected YAML structure: expected document node")
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return errors.New("unexpected YAML structure: expected mapping node at root")
	}

	commsMapping, err := findOrCreateMapping(root, "comms")
	if err != nil {
		return err
	}

	alertsMapping, err := findOrCreateMapping(commsMapping, "linkAlerts")
	if err != nil {
		return err
	}

	if noPeersBlock != nil {
		setScalarWithTag(alertsMapping, "noPeersBlock", fmt.Sprintf("%t", *noPeersBlock), "!!bool")
	}

	if restoredTone != nil {
		setScalarWithTag(alertsMapping, "restoredTone", fmt.Sprintf("%t", *restoredTone), "!!bool")
	}

	if restoredAfter != nil {
		setScalarWithTag(alertsMapping, "restoredAfterSeconds", strconv.Itoa(int(restoredAfter.Seconds())), "!!int")
	}

	return nil
}

// PersistGNSSConfig updates the GNSS configuration in the YAML config file
// and refreshes the in-memory config state. It preserves comments and key
// ordering in the YAML file by operating on the yaml.Node tree.
func (c *Config) PersistGNSSConfig(enable, sendAsNMEA, sendAsCoT bool, cotUID, source string) error {
	return c.persist("gnss config",
		func(doc *yaml.Node) error { return setGNSSConfig(doc, enable, sendAsNMEA, sendAsCoT, cotUID, source) },
		map[string]any{
			"gnss.enable": enable,
			"gnss.sendAsExternalGNSSSource.sendAsNMEA": sendAsNMEA,
			"gnss.sendAsExternalGNSSSource.sendAsCoT":  sendAsCoT,
			"gnss.sendAsExternalGNSSSource.cotUID":     cotUID,
			"gnss.source":                              source,
		})
}

// PersistSetupAndAuth atomically flips setup.complete and auth.enable in a
// single yaml read-modify-write. The setup wizard handler calls this exactly
// once at the end of a successful ApplySetup so the device transitions from
// "wizard reachable, auth off" to "wizard locked, auth on" in one step;
// replaceFile says how far that holds in a power cut. Splitting the writes
// opens a window where a crash between them leaves auth on without the user
// ever finishing setup, locking them out — which is why this is a single
// combined helper rather than two independent setters.
func (c *Config) PersistSetupAndAuth(setupComplete, authEnable bool) error {
	return c.persist("setup/auth config",
		func(doc *yaml.Node) error { return setSetupAndAuth(doc, setupComplete, authEnable) },
		map[string]any{"setup.complete": setupComplete, "auth.enable": authEnable})
}

// setSetupAndAuth finds or creates the setup and auth sections in the YAML
// document and sets setup.complete and auth.enable in a single pass.
func setSetupAndAuth(doc *yaml.Node, setupComplete, authEnable bool) error {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return fmt.Errorf("unexpected YAML structure: expected document node")
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("unexpected YAML structure: expected mapping node at root")
	}

	setupMapping, err := findOrCreateMapping(root, "setup")
	if err != nil {
		return err
	}

	setScalarValue(setupMapping, "complete", strconv.FormatBool(setupComplete))

	authMapping, err := findOrCreateMapping(root, "auth")
	if err != nil {
		return err
	}

	setScalarValue(authMapping, "enable", strconv.FormatBool(authEnable))

	return nil
}

// setGNSSConfig finds or creates the gnss section in the YAML document and
// sets all GNSS configuration keys.
func setGNSSConfig(doc *yaml.Node, enable, sendAsNMEA, sendAsCoT bool, cotUID, source string) error {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return fmt.Errorf("unexpected YAML structure: expected document node")
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("unexpected YAML structure: expected mapping node at root")
	}

	gnssMapping, err := findOrCreateMapping(root, "gnss")
	if err != nil {
		return err
	}

	setScalarValue(gnssMapping, "enable", strconv.FormatBool(enable))
	setScalarWithTag(gnssMapping, "source", source, "!!str")

	sendMapping, err := findOrCreateMapping(gnssMapping, "sendAsExternalGNSSSource")
	if err != nil {
		return err
	}

	setScalarValue(sendMapping, "sendAsNMEA", strconv.FormatBool(sendAsNMEA))
	setScalarValue(sendMapping, "sendAsCoT", strconv.FormatBool(sendAsCoT))
	setScalarWithTag(sendMapping, "cotUID", cotUID, "!!str")

	return nil
}
