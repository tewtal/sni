package usb2p

// CRC16 computes the reflected CRC-16/IBM (MODBUS) over data: init 0xFFFF,
// polynomial 0xA001 (reflected 0x8005), LSB-first (not CCITT). The frame header
// CRC covers the fixed 0x18 header bytes.
func CRC16(data []byte) uint16 {
	crc := uint16(CRC16Init)
	for _, b := range data {
		crc ^= uint16(b)
		for i := 0; i < 8; i++ {
			if crc&1 != 0 {
				crc = (crc >> 1) ^ 0xA001
			} else {
				crc >>= 1
			}
		}
	}
	return crc
}
