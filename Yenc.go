package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-while/NZBreX/yenc" // fork of chrisfarms with little mods
	"github.com/javi11/nzbparser"
)

type yenc_item struct {
	item  *segmentChanItem
	yPart *yenc.Part
	//	s *SESSION
}

// yencBaseName returns the name for the merged file, and for its part files before their number.
func yencBaseName(file *nzbparser.NzbFile) string {
	if base, ok := safeFileName(file.Filename); ok {
		return base
	}
	return SHA256str(file.Subject) // no usable name in the subject
}

// yencNames holds the names of an NZB's files, in lower case: Windows and macOS keep
// one file for two names that differ only in case.
type yencNames map[string]bool

// take reports whether name is free, and takes it. Merged files and part files share
// a folder, so "x.001" and "x" are not free together: "x.001" is also a part of "x".
func (names yencNames) take(name string) bool {
	name = strings.ToLower(name)
	whole := "" // the file that name could be a part of
	if ext := filepath.Ext(name); len(ext) > 1 && strings.Trim(ext[1:], "0123456789") == "" {
		whole = strings.TrimSuffix(name, ext)
	}
	// "x/" (no file name has a slash): a file named like a part of x is there
	if names[name] || names[name+"/"] || whole != "" && names[whole] {
		return false
	}
	names[name] = true
	if whole != "" {
		names[whole+"/"] = true
	}
	return true
}

func (s *SESSION) YencMerge(result *string) {
	if !cfg.opt.YencMerge || !cacheON {
		return
	}
	var waitMerge sync.WaitGroup
	mergeStart := time.Now().Unix()
	dlog(always, "Experimental YencWrite: try merging files....")
	files := [][]*segmentChanItem{} // the items of each file in the NZB: they are next to each other
	for i, item := range s.segmentList {
		if i == 0 || item.file != s.segmentList[i-1].file {
			files = append(files, nil)
		}
		files[len(files)-1] = append(files[len(files)-1], item)
	}

	for _, items := range files {
		// launch merging in parallel
		waitMerge.Add(1)
		getCoreLimiter()
		go func(items []*segmentChanItem, waitMerge *sync.WaitGroup) {
			defer returnCoreLimiter()
			defer waitMerge.Done()
			file := items[0].file
			filename := file.Filename
			// the filename comes from the article subject: only its last element
			// may name the target ("../../x" wrote outside the cache dir)
			safe, ok := safeFileName(filename)
			if !ok {
				dlog(always, "ERROR YencMerge: refusing filename %q from the subject", filename)
				return
			}
			target := filepath.Join(cfg.opt.Cachedir, s.yencHashedname, "yenc", safe)
			if FileExists(target) {
				dlog(always, "ERROR YencMerge: exists target='%s'", target)
				return
			}
			dlog(always, "YencMerge: try merge fn='%s'", filename)
			var parts []string // the part files in order
			missing, firstMissing := 0, 0
			miss := func(number, count int) {
				if missing == 0 {
					firstMissing = number
				}
				missing += count
			}
			last := 0 // highest part number so far: the items are sorted by it
			for i, item := range items {
				number := item.segment.Number
				if i > 0 && number == items[i-1].segment.Number {
					continue // posted twice: both articles have the same part file
				}
				if number-1 > last {
					miss(last+1, number-1-last) // the NZB does not list them
				}
				last = max(last, number)
				_, _, _, fp, _ := cache.GetYenc(item) // fp is "/path/to/cache/{yencHashedname}/yenc/[filename}.NNNN" file
				if FileExists(fp) {
					parts = append(parts, fp)
				} else {
					miss(number, 1)
				}
			}
			for _, segment := range file.Segments {
				if segment.Number > last { // listed with an invalid message-id: it has no item
					miss(last+1, segment.Number-last)
					last = segment.Number
				}
			}
			if missing != 0 {
				// Nothing is written: under its final name a padded file looked finished, and the
				// next run, with all parts there, did not replace it. The part files stay for that run.
				dlog(always, "ERROR YencMerge: fn='%s' not merged: %d parts missing, first partNo=%d (%d parts are there)", filename, missing, firstMissing, len(parts))
				return
			}
			if file.TotalSegments > last {
				// only a warning: the number pair in the subject may count something else
				dlog(always, "WARN YencMerge: fn='%s' may be incomplete: %d parts by its subject, the NZB lists %d", filename, file.TotalSegments, last)
			}
			// AppendFile appends: a .tmp left by a killed merge would stay in front of the parts
			if err := os.Remove(target + ".tmp"); err != nil && !os.IsNotExist(err) {
				dlog(always, "ERROR YencMerge: remove old .tmp fn='%s' err='%v'", filename, err)
				return
			}
			defer os.Remove(target + ".tmp") // on errors: after the rename there is none
			for _, fp := range parts {
				if cfg.opt.Debug {
					dlog(always, "... merging part: '%s'", filepath.Base(fp))
				}
				if err := AppendFile(fp, target+".tmp", false); err != nil {
					dlog(always, "ERROR YencMerge AppendFile err='%v'", err)
					return
				}
			}

			// debug verify testhash
			testhash := ""
			switch filename {
			case "debian-11.1.0-i386-DVD-1.iso":
				testhash = "d3af1d61414b3e9b2278aeedb2416bf7d1542c5d7d5668e058adc4b331baf885"
			case "debian-11.6.0-amd64-netinst.iso":
				testhash = "e482910626b30f9a7de9b0cc142c3d4a079fbfa96110083be1d0b473671ce08d"
			case "debian-12.2.0-amd64-netinst.iso":
				testhash = "23ab444503069d9ef681e3028016250289a33cc7bab079259b73100daee0af66"
			case "debian-12.9.0-amd64-DVD-1.iso":
				testhash = "d336415ab09c0959d4ef32384637d8b15fcaee12a04154d69bbca8b4442d2aa3"
			case "ubuntu-22.04-live-server-amd64.iso":
				testhash = "84aeaf7823c8c61baa0ae862d0a06b03409394800000b3235854a6b38eb4856f"
			case "ubuntu-24.04-live-server-amd64.iso":
				testhash = "8762f7e74e4d64d72fceb5f70682e6b069932deedb4949c6975d0f0fe0a91be3"
			}
			if testhash != "" {
				dlog(always, "YencMerge: wait ... sha256sum fn='%s'", filename)
				hash, err := SHA256SumFile(target + ".tmp")
				if err != nil {
					dlog(always, "ERROR YencMerge: fn='%s' SHA256SumFile err='%v'", target+".tmp", err)
					return
				}
				if hash != testhash {
					dlog(always, "ERROR YencMerge: fn='%s' has hash='%s' != '%s'", filename, hash, testhash)
					os.Remove(target + ".tmp")
					return
				}
				dlog(always, "YencMerge: Verify hash OK fn='%s'", filename)
			} // end debug verify testhash

			// finally rename
			if err := os.Rename(target+".tmp", target); err != nil {
				dlog(always, "ERROR YencMerge: move .tmp failed fn='%s' err='%v'", filename, err)
				return
			}
			if cfg.opt.YencDelParts { // only now: until the rename they are the only good copy
				for _, fp := range parts {
					if err := os.Remove(fp); err != nil {
						dlog(always, "ERROR YencMerge: remove part err='%v'", err)
					}
				}
			}
			dlog(always, "YencMerge: OK fn='%s' target='%s'", filename, target)
		}(items, &waitMerge) // end go func
	} // end for files

	waitMerge.Wait()
	mergeTook := time.Now().Unix() - mergeStart
	*result = *result + fmt.Sprintf("\n\n> MergeTook: %d sec", mergeTook)

} // end func YencMerge
