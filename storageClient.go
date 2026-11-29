package main

import (
	"time"
)

// ClientAdd Add New Client to Translations.
//
// Each call creates a brand-new client with its own dedicated packet channels,
// so concurrent or repeated play requests for the same stream never share a
// receive channel. The returned epoch is the stream's current puller epoch;
// packets tagged with an older epoch must be ignored by the owning session.
func (obj *StorageST) ClientAdd(streamID string, mode int) (string, chan clientPacket, chan *[]byte, uint64, error) {
	obj.mutex.Lock()
	defer obj.mutex.Unlock()
	streamTmp, ok := obj.Streams[streamID]
	if !ok {
		return "", nil, nil, 0, ErrorStreamNotFound
	}
	//Generate UUID client
	cid, err := generateUUID()
	if err != nil {
		return "", nil, nil, 0, err
	}
	chAV := make(chan clientPacket, 2000)
	chRTP := make(chan *[]byte, 2000)

	streamTmp.clients[cid] = ClientST{
		mode:              mode,
		epoch:             streamTmp.epoch,
		outgoingAVPacket:  chAV,
		outgoingRTPPacket: chRTP,
		signals:           make(chan int, 100),
	}
	streamTmp.ack = time.Now()
	obj.Streams[streamID] = streamTmp
	return cid, chAV, chRTP, streamTmp.epoch, nil

}

// ClientDelete removes a client and closes its channels. It is idempotent:
// deleting an unknown or already-deleted client is a no-op, which makes every
// session teardown path safe to run more than once.
func (obj *StorageST) ClientDelete(streamID string, cid string) {
	obj.mutex.Lock()
	defer obj.mutex.Unlock()
	streamTmp, ok := obj.Streams[streamID]
	if !ok {
		return
	}
	client, ok := streamTmp.clients[cid]
	if !ok {
		return
	}
	delete(streamTmp.clients, cid)
	close(client.outgoingAVPacket)
	close(client.outgoingRTPPacket)
	obj.Streams[streamID] = streamTmp
}

// ClientCount returns the number of active playback sessions on a stream.
// Ended sessions remove themselves synchronously, so the count can never
// include a finished session.
func (obj *StorageST) ClientCount(streamID string) int {
	obj.mutex.Lock()
	defer obj.mutex.Unlock()
	if streamTmp, ok := obj.Streams[streamID]; ok {
		return len(streamTmp.clients)
	}
	return 0
}

// ClientHas reports whether a stream currently has at least one live client.
// On-demand pullers consult this to exit when nobody is watching.
func (obj *StorageST) ClientHas(streamID string) bool {
	return obj.ClientCount(streamID) > 0
}
