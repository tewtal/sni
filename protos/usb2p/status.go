package usb2p

import "fmt"

// statusNames maps device status codes to their symbolic names.
var statusNames = map[uint8]string{
	StatusOK:               "OK",
	StatusEMSGSIZE:         "EMSGSIZE",
	StatusERANGE:           "ERANGE",
	StatusENOENT:           "ENOENT",
	StatusEACCES:           "EACCES",
	StatusEBUSY:            "EBUSY",
	StatusENFILE:           "ENFILE",
	StatusEUNREPRESENTABLE: "EUNREPRESENTABLE",
	StatusEBADHDR:          "EBADHDR",
	StatusEQUEUEFULL:       "EQUEUEFULL",
	StatusECANCELLED:       "ECANCELLED",
	StatusETIMEDOUT:        "ETIMEDOUT",
	StatusEINVAL:           "EINVAL",
	StatusEUNSUPPORTED:     "EUNSUPPORTED",
	StatusEBADSTATE:        "EBADSTATE",
	StatusWATCH_DROPPED:    "WATCH_DROPPED",
	StatusEIO:              "EIO",
	StatusEBADF:            "EBADF",
}

// StatusString returns a human-readable name for a device status code.
func StatusString(status uint8) string {
	if name, ok := statusNames[status]; ok {
		return name
	}
	return fmt.Sprintf("status(%#02x)", status)
}
