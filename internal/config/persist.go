package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"
)

// GetConfigFilePath returns the path of the config file currently in use.
func (c *Config) GetConfigFilePath() string {
	return c.v.ConfigFileUsed()
}

// PersistBLOSConfig updates the blos.enable value in the YAML config file
// and refreshes the in-memory config state. It preserves comments and key
// ordering in the YAML file by operating on the yaml.Node tree.
func (c *Config) PersistBLOSConfig(enable bool) error {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()

	filePath := c.v.ConfigFileUsed()
	if filePath == "" {
		return fmt.Errorf("no config file path configured")
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("reading config file: %w", err)
	}

	var doc yaml.Node

	err = yaml.Unmarshal(data, &doc)
	if err != nil {
		return fmt.Errorf("parsing config file: %w", err)
	}

	err = setBLOSEnable(&doc, enable)
	if err != nil {
		return fmt.Errorf("updating blos.enable: %w", err)
	}

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}

	//nolint:gosec // config file permissions match the original file
	err = os.WriteFile(filePath, out, 0644)
	if err != nil {
		return fmt.Errorf("writing config file: %w", err)
	}

	// Update in-memory state immediately without waiting for fsnotify.
	c.v.Set("blos.enable", enable)
	c.reload()

	return nil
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
// a null node are dropped on marshal. A key that holds a value or a list is an
// error, because that is somebody's data.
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

// PersistCommsConfig updates the comms.enable, comms.controlSource and
// comms.roapi.enable values in the YAML config file and refreshes the
// in-memory config state. A nil roapi leaves comms.roapi.enable alone. It
// preserves comments and key ordering by operating on the yaml.Node tree.
func (c *Config) PersistCommsConfig(enable bool, controlSource string, roapi *bool) error {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()

	filePath := c.v.ConfigFileUsed()
	if filePath == "" {
		return fmt.Errorf("no config file path configured")
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("reading config file: %w", err)
	}

	var doc yaml.Node

	err = yaml.Unmarshal(data, &doc)
	if err != nil {
		return fmt.Errorf("parsing config file: %w", err)
	}

	if err = setCommsConfig(&doc, enable, controlSource, roapi); err != nil {
		return fmt.Errorf("updating comms config: %w", err)
	}

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}

	//nolint:gosec // config file permissions match the original file
	err = os.WriteFile(filePath, out, 0644)
	if err != nil {
		return fmt.Errorf("writing config file: %w", err)
	}

	// Update in-memory state immediately without waiting for fsnotify.
	c.v.Set("comms.enable", enable)
	c.v.Set("comms.controlSource", controlSource)

	if roapi != nil {
		c.v.Set("comms.roapi.enable", *roapi)
	}

	c.reload()

	return nil
}

// setCommsConfig finds or creates the comms section in the YAML document and
// sets the enable and controlSource keys, and roapi.enable when roapi is set.
func setCommsConfig(doc *yaml.Node, enable bool, controlSource string, roapi *bool) error {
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

	if roapi != nil {
		roapiMapping, err := findOrCreateMapping(commsMapping, "roapi")
		if err != nil {
			return err
		}

		setScalarValue(roapiMapping, "enable", strconv.FormatBool(*roapi))
	}

	return nil
}

// PersistCommsRoapiTalkgroup updates comms.roapi.talkgroup in the YAML config
// file and refreshes the in-memory config state. It preserves comments and key
// ordering by operating on the yaml.Node tree.
func (c *Config) PersistCommsRoapiTalkgroup(talkgroup int) error {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()

	filePath := c.v.ConfigFileUsed()
	if filePath == "" {
		return errors.New("no config file path configured")
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("reading config file: %w", err)
	}

	var doc yaml.Node

	err = yaml.Unmarshal(data, &doc)
	if err != nil {
		return fmt.Errorf("parsing config file: %w", err)
	}

	if err = setCommsRoapiTalkgroup(&doc, talkgroup); err != nil {
		return fmt.Errorf("updating comms.roapi config: %w", err)
	}

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}

	//nolint:gosec // config file permissions match the original file
	err = os.WriteFile(filePath, out, 0644)
	if err != nil {
		return fmt.Errorf("writing config file: %w", err)
	}

	// Update in-memory state immediately without waiting for fsnotify.
	c.v.Set("comms.roapi.talkgroup", talkgroup)
	c.reload()

	return nil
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
	c.persistMu.Lock()
	defer c.persistMu.Unlock()

	filePath := c.v.ConfigFileUsed()
	if filePath == "" {
		return fmt.Errorf("no config file path configured")
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("reading config file: %w", err)
	}

	var doc yaml.Node

	err = yaml.Unmarshal(data, &doc)
	if err != nil {
		return fmt.Errorf("parsing config file: %w", err)
	}

	if err = setCommsAudio(&doc, speakerVolume, micVolume, agc); err != nil {
		return fmt.Errorf("updating comms.audio config: %w", err)
	}

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}

	//nolint:gosec // config file permissions match the original file
	err = os.WriteFile(filePath, out, 0644)
	if err != nil {
		return fmt.Errorf("writing config file: %w", err)
	}

	// Update in-memory state immediately without waiting for fsnotify.
	if speakerVolume != nil {
		c.v.Set("comms.audio.speakerVolume", *speakerVolume)
	}

	if micVolume != nil {
		c.v.Set("comms.audio.micVolume", *micVolume)
	}

	if agc != nil {
		c.v.Set("comms.audio.agc", *agc)
	}

	c.reload()

	return nil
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
	c.persistMu.Lock()
	defer c.persistMu.Unlock()

	// Normalize once so the file always equals the effective value: round to
	// whole seconds, then clamp to the supported range.
	if restoredAfter != nil {
		norm := clampDuration(restoredAfter.Round(time.Second),
			CommsLinkAlertsRestoredAfterMin, CommsLinkAlertsRestoredAfterMax)
		restoredAfter = &norm
	}

	filePath := c.v.ConfigFileUsed()
	if filePath == "" {
		return errors.New("no config file path configured")
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("reading config file: %w", err)
	}

	var doc yaml.Node

	err = yaml.Unmarshal(data, &doc)
	if err != nil {
		return fmt.Errorf("parsing config file: %w", err)
	}

	if err = setCommsLinkAlerts(&doc, noPeersBlock, restoredTone, restoredAfter); err != nil {
		return fmt.Errorf("updating comms.linkAlerts config: %w", err)
	}

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}

	//nolint:gosec // config file permissions match the original file
	err = os.WriteFile(filePath, out, 0644)
	if err != nil {
		return fmt.Errorf("writing config file: %w", err)
	}

	// Update in-memory state immediately without waiting for fsnotify.
	if noPeersBlock != nil {
		c.v.Set("comms.linkAlerts.noPeersBlock", *noPeersBlock)
	}

	if restoredTone != nil {
		c.v.Set("comms.linkAlerts.restoredTone", *restoredTone)
	}

	if restoredAfter != nil {
		c.v.Set("comms.linkAlerts.restoredAfterSeconds", int(restoredAfter.Seconds()))
	}

	c.reload()

	return nil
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
	c.persistMu.Lock()
	defer c.persistMu.Unlock()

	filePath := c.v.ConfigFileUsed()
	if filePath == "" {
		return fmt.Errorf("no config file path configured")
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("reading config file: %w", err)
	}

	var doc yaml.Node

	err = yaml.Unmarshal(data, &doc)
	if err != nil {
		return fmt.Errorf("parsing config file: %w", err)
	}

	if err = setGNSSConfig(&doc, enable, sendAsNMEA, sendAsCoT, cotUID, source); err != nil {
		return fmt.Errorf("updating gnss config: %w", err)
	}

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}

	//nolint:gosec // config file permissions match the original file
	err = os.WriteFile(filePath, out, 0644)
	if err != nil {
		return fmt.Errorf("writing config file: %w", err)
	}

	// Update in-memory state immediately without waiting for fsnotify.
	c.v.Set("gnss.enable", enable)
	c.v.Set("gnss.sendAsExternalGNSSSource.sendAsNMEA", sendAsNMEA)
	c.v.Set("gnss.sendAsExternalGNSSSource.sendAsCoT", sendAsCoT)
	c.v.Set("gnss.sendAsExternalGNSSSource.cotUID", cotUID)
	c.v.Set("gnss.source", source)
	c.reload()

	return nil
}

// PersistSetupAndAuth atomically flips setup.complete and auth.enable in a
// single yaml read-modify-write. The setup wizard handler calls this exactly
// once at the end of a successful ApplySetup so the device transitions from
// "wizard reachable, auth off" to "wizard locked, auth on" in one durable
// step. Splitting the writes opens a window where a crash between them leaves
// auth on without the user ever finishing setup, locking them out — which is
// why this is a single combined helper rather than two independent setters.
func (c *Config) PersistSetupAndAuth(setupComplete, authEnable bool) error {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()

	filePath := c.v.ConfigFileUsed()
	if filePath == "" {
		return fmt.Errorf("no config file path configured")
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("reading config file: %w", err)
	}

	var doc yaml.Node

	err = yaml.Unmarshal(data, &doc)
	if err != nil {
		return fmt.Errorf("parsing config file: %w", err)
	}

	if err = setSetupAndAuth(&doc, setupComplete, authEnable); err != nil {
		return fmt.Errorf("updating setup/auth config: %w", err)
	}

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}

	//nolint:gosec // config file permissions match the original file
	err = os.WriteFile(filePath, out, 0644)
	if err != nil {
		return fmt.Errorf("writing config file: %w", err)
	}

	c.v.Set("setup.complete", setupComplete)
	c.v.Set("auth.enable", authEnable)
	c.reload()

	return nil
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
