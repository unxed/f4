package usbeject

import "testing"

func TestDecodeDiskutilInfoRequiresTypedSafetyFields(t *testing.T) {
	const document = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>DeviceIdentifier</key><string>disk4</string>
  <key>MediaName</key><string>USB &amp; Backup</string>
  <key>BusProtocol</key><string>USB</string>
  <key>Internal</key><false/>
  <key>Whole</key><true/>
  <key>Size</key><integer>34359738368</integer>
</dict></plist>`
	var info diskutilInfo
	if err := decodeDiskutil([]byte(document), &info); err != nil {
		t.Fatal(err)
	}
	if info.DeviceIdentifier != "disk4" || info.MediaName != "USB & Backup" ||
		info.BusProtocol != "USB" || info.Internal == nil || *info.Internal || !info.Whole {
		t.Fatalf("diskutil info = %+v", info)
	}
	if err := decodeDiskutil([]byte(`<plist><dict><key>Internal</key><string>false</string></dict></plist>`), &info); err != nil {
		t.Fatal(err)
	}
	if info.Internal != nil || info.Whole {
		t.Fatalf("untyped or absent safety fields were accepted: %+v", info)
	}
}

func TestDecodeDiskutilInventoryRejectsAmbiguousDictionaries(t *testing.T) {
	const document = `<plist><dict><key>AllDisksAndPartitions</key><array><dict>
<key>DeviceIdentifier</key><string>disk4</string>
<key>Partitions</key><array><dict><key>DeviceIdentifier</key><string>disk4s1</string>
<key>Content</key><string>EFI</string></dict></array>
</dict></array></dict></plist>`
	var inventory diskutilInventory
	if err := decodeDiskutil([]byte(document), &inventory); err != nil {
		t.Fatal(err)
	}
	disks := inventory.AllDisksAndPartitions
	if len(disks) != 1 || disks[0].DeviceIdentifier != "disk4" || len(disks[0].Partitions) != 1 ||
		disks[0].Partitions[0].DeviceIdentifier != "disk4s1" || disks[0].Partitions[0].Content != "EFI" {
		t.Fatalf("diskutil inventory = %+v", inventory)
	}
	const ambiguous = `<plist><dict><key>AllDisksAndPartitions</key><array/>
<key>AllDisksAndPartitions</key><array/></dict></plist>`
	if err := decodeDiskutil([]byte(ambiguous), &inventory); err == nil {
		t.Fatal("duplicate property list key was accepted")
	}
}
