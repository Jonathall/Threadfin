package src

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strconv"
)

func makeInteraceFromHDHR(content []byte, playlistName, id string) (channels []interface{}, err error) {

	channels = make([]interface{}, 0)

	var hdhrData []interface{}

	err = json.Unmarshal(content, &hdhrData)
	if err != nil {
		return channels, err
	}

	for _, d := range hdhrData {

		// A malformed entry (non-object, missing fields, numeric
		// GuideNumber) must skip that channel, never panic the
		// process from a maintenance goroutine.
		data, ok := d.(map[string]interface{})
		if !ok {
			showInfo("HDHR:Skipping non-object lineup entry from " + playlistName)
			continue
		}

		name, _ := data["GuideName"].(string)
		url, _ := data["URL"].(string)
		if len(name) == 0 || len(url) == 0 {
			showInfo("HDHR:Skipping lineup entry without GuideName/URL from " + playlistName)
			continue
		}

		var guideNumber string
		switch v := data["GuideNumber"].(type) {
		case string:
			guideNumber = v
		case float64:
			guideNumber = strconv.FormatFloat(v, 'f', -1, 64)
		}

		var channel = make(map[string]string)
		channel["group-title"] = playlistName
		channel["name"] = name
		channel["tvg-id"] = name
		channel["url"] = url
		channel["ID-"+id] = guideNumber
		channel["_uuid.key"] = "ID-" + id
		channel["_values"] = playlistName + " " + name

		channels = append(channels, channel)

	}

	return
}

func getCapability() (xmlContent []byte, err error) {

	var capability Capability
	var buffer bytes.Buffer

	capability.Xmlns = "urn:schemas-upnp-org:device-1-0"
	capability.URLBase = System.ServerProtocol.WEB + "://" + System.Domain

	capability.SpecVersion.Major = 1
	capability.SpecVersion.Minor = 0

	capability.Device.DeviceType = "urn:schemas-upnp-org:device:MediaServer:1"
	capability.Device.FriendlyName = System.Name
	capability.Device.Manufacturer = "Silicondust"
	capability.Device.ModelName = "HDTC-2US"
	capability.Device.ModelNumber = "HDTC-2US"
	capability.Device.SerialNumber = ""
	capability.Device.UDN = "uuid:" + System.DeviceID

	output, err := xml.MarshalIndent(capability, " ", "  ")
	if err != nil {
		ShowError(err, 1003)
	}

	buffer.Write([]byte(xml.Header))
	buffer.Write([]byte(output))
	xmlContent = buffer.Bytes()

	return
}

func getDiscover() (jsonContent []byte, err error) {

	var discover Discover

	discover.BaseURL = System.ServerProtocol.WEB + "://" + System.Domain
	discover.DeviceAuth = System.AppName
	discover.DeviceID = System.DeviceID
	discover.FirmwareName = "bin_" + System.Version
	discover.FirmwareVersion = System.Version
	discover.FriendlyName = System.Name

	discover.LineupURL = fmt.Sprintf("%s://%s/lineup.json", System.ServerProtocol.DVR, System.Domain)
	discover.Manufacturer = "Golang"
	discover.ModelNumber = System.Version
	discover.TunerCount = Settings.Tuner

	jsonContent, err = json.MarshalIndent(discover, "", "  ")

	return
}

func getLineupStatus() (jsonContent []byte, err error) {

	var lineupStatus LineupStatus

	lineupStatus.ScanInProgress = scanInProgressInt()
	lineupStatus.ScanPossible = 0
	lineupStatus.Source = "Cable"
	lineupStatus.SourceList = []string{"Cable"}

	jsonContent, err = json.MarshalIndent(lineupStatus, "", "  ")

	return
}

func getLineup() (jsonContent []byte, err error) {

	var lineup = make(Lineup, 0)

	switch Settings.EpgSource {

	case "PMS":
		for i, dsa := range snapshotStreamsActive() {

			var m3uChannel M3UChannelStructXEPG

			err = json.Unmarshal([]byte(mapToJSON(dsa)), &m3uChannel)
			if err != nil {
				return
			}

			var stream LineupStream
			stream.GuideName = m3uChannel.Name
			switch len(m3uChannel.UUIDValue) {

			case 0:
				stream.GuideNumber = fmt.Sprintf("%d", i+1000)
				guideNumber, err := getGuideNumberPMS(stream.GuideName)
				if err != nil {
					ShowError(err, 0)
				}

				// Keep the fallback number when pms.json is
				// unreadable instead of blanking every channel.
				if len(guideNumber) > 0 {
					stream.GuideNumber = guideNumber
				}

			default:
				stream.GuideNumber = m3uChannel.UUIDValue

			}

			stream.URL, err = createStreamingURL("DVR", m3uChannel.FileM3UID, stream.GuideNumber, m3uChannel.Name, m3uChannel.URL, nil, nil, nil)
			if err == nil {
				lineup = append(lineup, stream)
			} else {
				ShowError(err, 1202)
			}

		}

	case "XEPG":
		for _, dxc := range snapshotXEPGChannels() {

			var xepgChannel XEPGChannelStruct
			err = json.Unmarshal([]byte(mapToJSON(dxc)), &xepgChannel)
			if err != nil {
				return
			}

			if xepgChannel.XActive == true && !xepgChannel.XHideChannel && !channelInQuarantine(xepgChannel) {
				var stream LineupStream
				stream.GuideName = xepgChannel.XName
				stream.GuideNumber = xepgChannel.XChannelID
				//stream.URL = fmt.Sprintf("%s://%s/stream/%s-%s", System.ServerProtocol.DVR, System.Domain, xepgChannel.FileM3UID, base64.StdEncoding.EncodeToString([]byte(xepgChannel.URL)))
				stream.URL, err = createStreamingURL("DVR", xepgChannel.FileM3UID, xepgChannel.XChannelID, xepgChannel.XName, xepgChannel.URL, xepgChannel.BackupChannel1, xepgChannel.BackupChannel2, xepgChannel.BackupChannel3)
				if err == nil {
					lineup = append(lineup, stream)
				} else {
					ShowError(err, 1202)
				}

			}

		}

	}

	jsonContent, err = json.MarshalIndent(lineup, "", "  ")

	pmsCacheMutex.Lock()
	Data.Cache.PMS = nil
	pmsCacheMutex.Unlock()

	saveMapToJSONFile(System.File.URLS, snapshotStreamingURLS())

	return
}

func getGuideNumberPMS(channelName string) (pmsID string, err error) {

	// The whole lookup/insert runs under pmsCacheMutex (C6):
	// concurrent PMS lineup requests raced this map. The file
	// load/save are small and PMS-only; the save itself runs
	// outside the lock on a snapshot.
	pmsCacheMutex.Lock()
	defer pmsCacheMutex.Unlock()

	if len(Data.Cache.PMS) == 0 {

		Data.Cache.PMS = make(map[string]string)

		pms, err := loadJSONFileToMap(System.File.PMS)

		if err != nil {
			return "", err
		}

		for key, value := range pms {
			if str, ok := value.(string); ok {
				Data.Cache.PMS[key] = str
			}
		}

	}

	var getNewID = func(channelName string) (id string) {

		var i int

	newID:

		var ids []string
		id = fmt.Sprintf("id-%d", i)

		for _, v := range Data.Cache.PMS {
			ids = append(ids, v)
		}

		if indexOfString(id, ids) != -1 {
			i++
			goto newID
		}

		return
	}

	if value, ok := Data.Cache.PMS[channelName]; ok {

		pmsID = value

	} else {

		pmsID = getNewID(channelName)
		Data.Cache.PMS[channelName] = pmsID
		snapshot := make(map[string]string, len(Data.Cache.PMS))
		for name, id := range Data.Cache.PMS {
			snapshot[name] = id
		}
		pmsCacheMutex.Unlock()
		saveMapToJSONFile(System.File.PMS, snapshot)
		pmsCacheMutex.Lock()

	}

	return
}
