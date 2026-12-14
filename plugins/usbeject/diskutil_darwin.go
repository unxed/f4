package usbeject

import (
	"encoding/xml"
	"errors"
	"fmt"
)

type diskutilDisk struct {
	DeviceIdentifier string
	Content          string
	Partitions       []diskutilDisk
}

type diskutilInventory struct {
	AllDisksAndPartitions []diskutilDisk
}

type diskutilContainers struct {
	Containers []diskutilContainer
}

type diskutilContainer struct {
	ContainerReference string
	PhysicalStores     []diskutilDisk
	Volumes            []diskutilDisk
}

type diskutilInfo struct {
	DeviceIdentifier string
	MediaName        string
	BusProtocol      string
	Internal         *bool
	Whole            bool
}

// diskutilPlistNode models the XML property list printed by diskutil. Only
// dictionaries, arrays, strings and booleans are needed for device discovery.
type diskutilPlistNode struct {
	XMLName  xml.Name
	Text     string              `xml:",chardata"`
	Children []diskutilPlistNode `xml:",any"`
}

type diskutilPlistDict map[string]diskutilPlistNode

func (node diskutilPlistNode) dict() (diskutilPlistDict, error) {
	if node.XMLName.Local != "dict" || len(node.Children)%2 != 0 {
		return nil, errors.New("expected a property list dictionary")
	}
	fields := make(diskutilPlistDict, len(node.Children)/2)
	for i := 0; i < len(node.Children); i += 2 {
		key := node.Children[i]
		if key.XMLName.Local != "key" || len(key.Children) != 0 {
			return nil, errors.New("invalid property list dictionary key")
		}
		if _, exists := fields[key.Text]; exists {
			return nil, fmt.Errorf("duplicate property list key %q", key.Text)
		}
		fields[key.Text] = node.Children[i+1]
	}
	return fields, nil
}

func (node diskutilPlistNode) asString() string {
	if node.XMLName.Local == "string" && len(node.Children) == 0 {
		return node.Text
	}
	return ""
}

func (node diskutilPlistNode) asBool() *bool {
	if len(node.Children) != 0 {
		return nil
	}
	switch node.XMLName.Local {
	case "true", "false":
		value := node.XMLName.Local == "true"
		return &value
	default:
		return nil
	}
}

func diskutilPlistArray[T any](node diskutilPlistNode, item func(diskutilPlistDict) (T, error)) ([]T, error) {
	if node.XMLName.Local != "array" {
		return nil, errors.New("expected a property list array")
	}
	items := make([]T, 0, len(node.Children))
	for _, child := range node.Children {
		fields, err := child.dict()
		if err != nil {
			return nil, err
		}
		value, err := item(fields)
		if err != nil {
			return nil, err
		}
		items = append(items, value)
	}
	return items, nil
}

func decodeDiskutilDisk(fields diskutilPlistDict) (diskutilDisk, error) {
	disk := diskutilDisk{
		DeviceIdentifier: fields["DeviceIdentifier"].asString(),
		Content:          fields["Content"].asString(),
	}
	if partitions, exists := fields["Partitions"]; exists {
		var err error
		disk.Partitions, err = diskutilPlistArray(partitions, decodeDiskutilDisk)
		return disk, err
	}
	return disk, nil
}

func decodeDiskutilContainer(fields diskutilPlistDict) (diskutilContainer, error) {
	stores, err := diskutilPlistArray(fields["PhysicalStores"], decodeDiskutilDisk)
	if err != nil {
		return diskutilContainer{}, err
	}
	var volumes []diskutilDisk
	if raw, exists := fields["Volumes"]; exists {
		volumes, err = diskutilPlistArray(raw, decodeDiskutilDisk)
		if err != nil {
			return diskutilContainer{}, err
		}
	}
	return diskutilContainer{
		ContainerReference: fields["ContainerReference"].asString(),
		PhysicalStores:     stores,
		Volumes:            volumes,
	}, nil
}

func decodeDiskutil(data []byte, result any) error {
	var root diskutilPlistNode
	if err := xml.Unmarshal(data, &root); err != nil {
		return err
	}
	if root.XMLName.Local != "plist" || len(root.Children) != 1 {
		return errors.New("expected a single property list root")
	}
	fields, err := root.Children[0].dict()
	if err != nil {
		return err
	}
	switch out := result.(type) {
	case *diskutilInventory:
		out.AllDisksAndPartitions, err = diskutilPlistArray(fields["AllDisksAndPartitions"], decodeDiskutilDisk)
	case *diskutilContainers:
		out.Containers, err = diskutilPlistArray(fields["Containers"], decodeDiskutilContainer)
	case *diskutilInfo:
		whole := fields["Whole"].asBool()
		*out = diskutilInfo{
			DeviceIdentifier: fields["DeviceIdentifier"].asString(),
			MediaName:        fields["MediaName"].asString(),
			BusProtocol:      fields["BusProtocol"].asString(),
			Internal:         fields["Internal"].asBool(),
			Whole:            whole != nil && *whole,
		}
	default:
		return fmt.Errorf("unsupported diskutil response type %T", result)
	}
	return err
}
