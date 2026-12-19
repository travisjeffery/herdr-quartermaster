// Code generated for GitHub issue 434, step B1. DO NOT EDIT by hand
// beyond adding or removing a type: every type here writes its renamed
// JSON keys under both names and reads either (see internal/compatjson).

package main

import "github.com/travisjeffery/herdr-quartermaster/internal/compatjson"

func (v harnessState) MarshalJSON() ([]byte, error) {
	type plain harnessState
	return compatjson.Marshal(plain(v))
}

func (v *harnessState) UnmarshalJSON(data []byte) error {
	type plain harnessState
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rpcWorkerFile) MarshalJSON() ([]byte, error) {
	type plain rpcWorkerFile
	return compatjson.Marshal(plain(v))
}

func (v *rpcWorkerFile) UnmarshalJSON(data []byte) error {
	type plain rpcWorkerFile
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rpcStatusReply) MarshalJSON() ([]byte, error) {
	type plain rpcStatusReply
	return compatjson.Marshal(plain(v))
}

func (v *rpcStatusReply) UnmarshalJSON(data []byte) error {
	type plain rpcStatusReply
	return compatjson.Unmarshal(data, (*plain)(v))
}
