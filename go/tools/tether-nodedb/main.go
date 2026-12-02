package main

// nodedb-patch: decode/patch a meshzerod nodes.proto nodedb file.
//   nodedb-patch <file>                 -> dump
//   nodedb-patch <file> <numhex> <lat> <lon> -> patch that node's position, zero time
import (
	"fmt"
	"os"
	"strconv"

	"google.golang.org/protobuf/proto"

	mtproto "github.com/jbutlerdev/tether/go/internal/meshtastic/mtproto"
)

func main() {
	b, err := os.ReadFile(os.Args[1])
	if err != nil {
		panic(err)
	}
	var f mtproto.NodeInfoFile
	if err := proto.Unmarshal(b, &f); err != nil {
		panic(err)
	}
	patch := len(os.Args) == 5
	var num uint64
	var lat, lon int64
	if patch {
		num, _ = strconv.ParseUint(os.Args[2], 16, 32)
		lat, _ = strconv.ParseInt(os.Args[3], 10, 32)
		lon, _ = strconv.ParseInt(os.Args[4], 10, 32)
	}
	changed := false
	for _, ni := range f.Nodelist {
		if ni.Position != nil && (ni.Position.LatitudeI != 0 || patch) {
			fmt.Printf("!%08x lat=%d lon=%d time=%d\n", ni.Num, ni.Position.GetLatitudeI(), ni.Position.GetLongitudeI(), ni.Position.GetTime())
		} else {
			fmt.Printf("!%08x (no pos)\n", ni.Num)
		}
		if patch && ni.Num == uint32(num) && ni.Position != nil {
			ni.Position.LatitudeI = proto.Int32(int32(lat))
			ni.Position.LongitudeI = proto.Int32(int32(lon))
			ni.Position.Time = 0
			changed = true
		}
	}
	if patch && changed {
		out, err := proto.Marshal(&f)
		if err != nil {
			panic(err)
		}
		if err := os.WriteFile(os.Args[1], out, 0600); err != nil {
			panic(err)
		}
		fmt.Println("PATCHED")
	}
}
