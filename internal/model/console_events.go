package model

// ConsoleEventPosition is where a node's console shares stand: the log's epoch
// and the newest retained event that one of them covers, with sequence number 0
// when there is none. The zero value means that the node has no console share.
type ConsoleEventPosition struct {
	Epoch string `json:"epoch,omitempty"`
	Seq   uint64 `json:"seq,omitempty"`
}

// Valid accepts the zero value and a position within a log.
func (p ConsoleEventPosition) Valid() bool {
	return p == ConsoleEventPosition{} || ValidEventID(p.Epoch)
}
