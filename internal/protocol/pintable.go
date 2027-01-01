package protocol

import "sort"

// PinKind sorts the pins by what they are for.
type PinKind string

const (
	KindReading PinKind = "reading" // measured or decided by the controller
	KindSetting PinKind = "setting" // a value the owner chooses in the vendor app
	KindAlarm   PinKind = "alarm"   // raised by the controller: > 0 means raised
	KindInfo    PinKind = "info"    // identity: versions, MAC
	KindUnknown PinKind = "unknown" // written by the controller, meaning not known
)

// PinInfo describes one virtual pin. Vendor is the name in the vendor web
// app's pinAssignments, empty when the pin is not in it.
type PinInfo struct {
	Pin     int
	Name    string
	Vendor  string
	Kind    PinKind
	Type    string // "number", "integer", "switch" (0/1), "flag" (> 0 = raised), "text"
	Unit    string
	Meaning string
}

// PinTable is every pin docs/PROTOCOL.md knows of, named or not, in pin
// order.
var PinTable = []PinInfo{
	{PinRoomTemp, "", "roomTemp", KindReading, "number", "°F", "Room temperature"},
	{PinFinsTemp, "", "finsTemp", KindReading, "number", "°F", "Evaporator-fin temperature"},
	{PinStatus, "", "status", KindReading, "text", "", "Controller status word: OK, Hot, Cold, or a Room/Fins/Heater/Hardware fault"},
	{PinSetPoint, "", "setTemp", KindSetting, "number", "°F", "Set point: the room temperature the controller holds"},
	{PinFinsSetTemp, "", "finsSetTemp", KindSetting, "integer", "", "Fin-temperature setting (scale not known)"},
	{7, "", "", KindUnknown, "text", "", "Unnamed; seen holding \"30 sec\""},
	{PinHeaterDelay, "", "heaterDelay", KindSetting, "integer", "", "Heater delay (scale not known)"},
	{PinPowerOn, "", "powerOn", KindSetting, "switch", "", "Power switch in the app: 0 stops the controller cooling"},
	{PinNotifyOn, "", "notifyOn", KindSetting, "switch", "", "Vendor alerts enabled"},
	{PinTooHotTemp, "", "tooHotTemp", KindSetting, "number", "°F", "Too-hot alert threshold"},
	{PinAlarmHot, "", "", KindAlarm, "flag", "", "Too-hot alarm"},
	{14, "", "", KindUnknown, "text", "", "Unnamed"},
	{PinTooColdTemp, "", "tooColdTemp", KindSetting, "number", "°F", "Too-cold alert threshold"},
	{PinAlarmCold, "", "", KindAlarm, "flag", "", "Too-cold alarm"},
	{PinRSSI, "", "", KindReading, "integer", "dBm", "Wi-Fi signal strength"},
	{19, "", "", KindUnknown, "text", "", "Unnamed"},
	{PinFirmwareVersion, "", "firmwareVersion", KindInfo, "text", "", "Firmware version"},
	{21, "", "", KindUnknown, "text", "", "Unnamed"},
	{PinNotifyEmailOn, "", "notifyEmailOn", KindSetting, "switch", "", "Vendor email alerts"},
	{PinNotifySmsOn, "", "notifySmsOn", KindSetting, "switch", "", "Vendor SMS alerts"},
	{24, "", "", KindUnknown, "text", "", "Unnamed"},
	{PinMACAddress, "", "macAddress", KindInfo, "text", "", "MAC address"},
	{PinHeaterOn, "", "heaterOn", KindReading, "switch", "", "Heater warming the AC's sensor: the controller is calling for cooling"},
	{PinRoomSensorError, "", "", KindAlarm, "flag", "", "Room sensor fault"},
	{PinFinsSensorError, "", "", KindAlarm, "flag", "", "Fins sensor fault"},
	{PinHeaterError, "", "", KindAlarm, "flag", "", "Heater fault"},
	{33, "", "", KindUnknown, "text", "", "Unnamed"},
	{35, "", "", KindUnknown, "text", "", "Unnamed"},
	{PinHardwareRevision, "", "hardwareVersion", KindInfo, "text", "", "Hardware revision"},
	{PinNotifyOnSetPoint, "", "notifyOnSetPointChange", KindSetting, "switch", "", "Vendor alert when the set point changes"},
	{PinOfflineFlag, "", "offlineFlag", KindReading, "switch", "", "Offline flag (who writes it, and when, is not known)"},
}

func init() {
	for i := range PinTable {
		PinTable[i].Name = PinName(PinTable[i].Pin)
	}
	sort.SliceStable(PinTable, func(i, j int) bool { return PinTable[i].Pin < PinTable[j].Pin })
}

// LookupPin returns the table entry for a pin; a pin not in the table comes
// back as unknown under its pin_<n> name.
func LookupPin(pin int) PinInfo {
	for _, info := range PinTable {
		if info.Pin == pin {
			return info
		}
	}
	return PinInfo{Pin: pin, Name: PinName(pin), Kind: KindUnknown, Type: "text", Meaning: "Not in the pin table"}
}
