package main

import (
	//"bufio"
	//"bytes"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-while/go-loggedrwmutex"
	"github.com/javi11/nzbparser"
)

// validMessageID reports whether id is a message-id as RFC 3977 3.6 allows:
// "<", 1 to 248 printable US-ASCII characters other than ">", then ">".
// Spaces, control characters (CR, LF) and 8-bit bytes are not allowed.
func validMessageID(id string) bool {
	if len(id) < 3 || len(id) > 250 || id[0] != '<' || id[len(id)-1] != '>' {
		return false
	}
	for i := 1; i < len(id)-1; i++ {
		if c := id[i]; c < 0x21 || c > 0x7e || c == '>' {
			return false
		}
	}
	return true
}

// safeFileName returns the last element of a filename taken from an article
// subject, for use in a path, and false if nothing usable is left. Both '/'
// and '\\' count as separators, on every OS.
func safeFileName(name string) (string, bool) {
	base := path.Base(strings.ReplaceAll(name, `\`, "/"))
	switch {
	case base == "" || base == "." || base == ".." || base == "/", strings.ContainsRune(base, 0):
		return "", false
	}
	return base, true
}

func getCoreLimiter() {
	<-core_chan
}

func returnCoreLimiter() {
	core_chan <- struct{}{}
}

func getAsyncCoreLimiter() {
	<-async_core_chan
}

func returnAsyncCoreLimiter() {
	async_core_chan <- struct{}{}
}

/*
nzbfile=&nzbparser.Nzb{Comment:"", Meta:map[string]string{},
	Files:nzbparser.NzbFiles{
	nzbparser.NzbFile{
		Groups:[]string{"alt.binaries.gougouland"},
		Segments:nzbparser.NzbSegments{
			nzbparser.NzbSegment{Bytes:729047, Number:1, ID:"b9c5260e93724cd7a76d1b951b2c8717@ngPost"},
			nzbparser.NzbSegment{Bytes:729047, Number:1, ID:"a2f343f81b514fecbc7fbcb88b0e67bb@ngPost"},
			nzbparser.NzbSegment{Bytes:729184, Number:2, ID:"9dbcd79527b449deb1f686b3ad795c49@ngPost"},
			nzbparser.NzbSegment{Bytes:737522, Number:567, ID:"e27a7c05651e4880ab62328445bdc40a@ngPost"}
			},
		Poster:"32V49ZAnrYOCS@ngPost.com",
		Date:1681138800,
		Subject:"[1/1] \"debian-11.6.0-amd64-netinst.iso\" (1/568)",
		Number:1,
		Filename:"debian-11.6.0-amd64-netinst.iso",
		Basefilename:"debian-11.6.0-amd64-netinst",
		TotalSegments:568, Bytes:429739466}
	}, TotalFiles:1, Segments:581, TotalSegments:568, Bytes:429739466}
	*
*/

// maxNzbSize limits the unpacked size of an NZB file: the parser holds all of it
// in memory, and a small .gz can unpack to many GB. 256 MiB is about 2.5 million
// segments, or 1.8 TB of articles. maxNzbSegments limits their number as well: a
// session needs over 2 KB for each, and a crafted file fits four times as many.
var (
	maxNzbSize     int64 = 256 << 20
	maxNzbSegments       = 2500000
)

// nzbLimitReader fails once more than left bytes were read from r.
type nzbLimitReader struct {
	r    io.Reader
	left int64
}

func (l *nzbLimitReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if l.left -= int64(n); l.left < 0 {
		return 0, fmt.Errorf("NZB file too large: more than %d bytes unpacked", maxNzbSize)
	}
	return n, err
}

func loadNzbFile(path string) (*nzbparser.Nzb, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var parsedReader io.Reader

	// Check if the file is gzipped
	if strings.HasSuffix(strings.ToLower(path), ".gz") {
		gzReader, err := gzip.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer gzReader.Close()
		parsedReader = gzReader
	} else if strings.HasSuffix(strings.ToLower(path), ".zip") {
		// ZIP requires random access, can't stream directly
		// Need to read file info first
		fi, err := f.Stat()
		if err != nil {
			return nil, err
		}
		zipReader, err := zip.NewReader(f, fi.Size())
		if err != nil {
			return nil, err
		}
		// Find first .nzb file in ZIP
		if len(zipReader.File) == 0 {
			return nil, fmt.Errorf("zip file is empty")
		}
		var nzbFile *zip.File
		for _, zf := range zipReader.File {
			if strings.HasSuffix(strings.ToLower(zf.Name), ".nzb") {
				nzbFile = zf
				dlog(always, "loadNzbFile: found nzb file in zip: '%s'", zf.Name)
				break
			}
		}
		if nzbFile == nil {
			return nil, fmt.Errorf("no .nzb file found in zip archive")
		}
		rc, err := nzbFile.Open()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		parsedReader = rc
	} else {
		parsedReader = f
	}

	nzbfile, err := nzbparser.Parse(&nzbLimitReader{r: parsedReader, left: maxNzbSize})
	if err != nil {
		return nil, err
	}
	if nzbfile.Segments > maxNzbSegments {
		return nil, fmt.Errorf("NZB file too large: %d segments, the limit is %d", nzbfile.Segments, maxNzbSegments)
	}
	return nzbfile, nil
} // end func loadNzbFile

/*
// TODO!
func loadConfigFile(path string) (*CFG, error) {
	if file, err := os.ReadFile(path); err != nil {
		return nil, err
	} else {
		var loadedconfig CFG
		if err := json.Unmarshal(file, &loadedconfig); err != nil {
			return nil, err
		} else {
			return &loadedconfig, nil
		}
	}
} // end func loadConfigFile
*/

// loadProviderList loads the provider list from the configuration file.
// It reads the JSON file specified in cfg.opt.ProvFile into a local slice,
// initializes each enabled provider with a connection pool, and then publishes
// s.providerList and s.providerGroups under s.mux (the web stats reader locks it).
// Nothing shared is written while parsing, so concurrent sessions don't race.
func (cfg *Config) loadProviderList(s *SESSION, workerWGconnEstablish *sync.WaitGroup) error {
	file, err := os.ReadFile(cfg.opt.ProvFile)
	if err != nil {
		return err
	}
	var providers []Provider
	if err := json.Unmarshal(file, &providers); err != nil {
		return err
	}
	var providerList []*Provider
	var providerGroups []string
	id := 0
	providernames := make(map[string]bool)   // tmp map to check unique/duped provider names
	groupFirst := make(map[string]*Provider) // first provider of each group, to check for bad config combinations prevents bypass in pushDL/pushUP
	for n := range providers {
		if !providers[n].Enabled {
			dlog(cfg.opt.Debug, "CFG Skipped Provider (n=%d) '%s' because not enabled", n, providers[n].Name)
			continue
		}
		if providers[n].MaxConns <= 0 {
			// GoBootWorkers would never boot workers for it
			dlog(always, "CFG Skipped Provider (n=%d) '%s' because MaxConns=%d", n, providers[n].Name, providers[n].MaxConns)
			continue
		}
		if providers[n].Host == "" {
			// NewConnPool makes no pool for it
			dlog(always, "CFG Skipped Provider (n=%d) '%s' because Host is empty", n, providers[n].Name)
			continue
		}
		Name := providers[n].Name
		if providernames[Name] {
			// duplicate provider Name
			// release the workerWGconnEstablish counts taken for the providers loaded so far
			for range providerList {
				workerWGconnEstablish.Done()
			}
			return fmt.Errorf("error in loadProviderList duplicate provider.Name='%s' (n=%d) in config", Name, n)
		}
		providernames[Name] = true
		if providers[n].Group == "" {
			// a provider without a group is its own group. Set here, before anything reads it:
			// GoBootWorkers used to do this per provider while other goroutines read Group,
			// and providerGroups/providerACL here held "" for all of them.
			providers[n].Group = Name
		}
		Group := providers[n].Group

		// check for inconsistent configuration
		if groupFirst[Group] == nil {
			groupFirst[Group] = &providers[n]
		}
		if err := groupConflict(groupFirst[Group], &providers[n]); err != nil {
			dlog(always, "ERROR loadProviderList %v", err)
			os.Exit(1)
		}

		if !slices.Contains(providerGroups, Group) {
			// add group to providerGroups if not already present
			providerGroups = append(providerGroups, Group)
		}

		// every session gets its own copy of each provider
		p := &providers[n]
		// provider is ready to connect
		p.id = id
		p.mux = &loggedrwmutex.LoggedSyncRWMutex{Name: p.Name}
		// Add before NewConnPool: its Speedmeter and WatchOpenConnsThread goroutines
		// call workerWGconnEstablish.Wait() right away.
		// Released once per provider by GoBootWorkers, or by LaunchSession for proxy sessions.
		workerWGconnEstablish.Add(1)
		NewConnPool(s, p, workerWGconnEstablish)
		providerList = append(providerList, p)
		dlog(cfg.opt.Debug, "CFG Loaded Provider (id=%d) '%s'", id, p.Name)
		id++
	}
	s.mux.Lock()
	s.providerList = providerList
	s.providerGroups = providerGroups
	s.mux.Unlock()
	return nil
} // end func loadProviderList

// groupConflict refuses a provider whose NoDownload or NoUpload differs from the first one
// of its group: they share the group's queues, so each would do the other's work.
func groupConflict(first, p *Provider) error {
	if p.NoDownload != first.NoDownload {
		return fmt.Errorf("provider '%s'. set 'NoDownload' to same value in group '%s'!", p.Name, p.Group)
	}
	if p.NoUpload != first.NoUpload {
		return fmt.Errorf("provider '%s'. set 'NoUpload' to same value in group '%s'!", p.Name, p.Group)
	}
	return nil
}

// LoadHeadersFromFile loads headers from a file and returns them as a slice of strings.
// It ignores empty lines and checks for specific headers that should not be present.
// If the file does not exist or cannot be opened, it returns an error.
// If the file is empty or contains only empty lines, it returns nil.
// If the "Date:" header is not present, it adds it to the list of headers.
// If any of the headers in needHeaders are found, it logs an error and exits the program.
func LoadHeadersFromFile(path string) ([]string, error) {
	if path == "" {
		// ignore silenty because flag is empty / not set
		return nil, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var lines []string
	scanner := bufio.NewScanner(file)

	for scanner.Scan() {
		line := scanner.Text()
		if len(line) > 0 {
			lines = append(lines, line)
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	hasDate := false
	for _, line := range lines {
		for _, hdr := range needHeaders {
			if strings.HasPrefix(line, hdr) {
				dlog(always, "ERROR can not load header '%s' to cleanup!", hdr)
				os.Exit(1)
			}
		}
		if strings.HasPrefix(line, "Date:") {
			hasDate = true
		}
	}
	if !hasDate {
		// we have to cleanup the Date header because we supply a new one!
		lines = append(lines, "Date:")
	}
	return lines, nil
} // end func LoadHeadersFromFile

// AppendFileBytes appends null bytes to the end of a file.
// It opens the file in append mode, creates it if it does not exist, and writes the specified number of null bytes.
// If nullbytes is 0 or negative, it returns an error.
// If the file does not exist, it creates a new file with the specified number of null bytes.
// If the file exists, it appends the specified number of null bytes to the end of the file.
func AppendFileBytes(nullbytes int, dstPath string) (err error) {
	if nullbytes <= 0 {
		return fmt.Errorf("error AppendFileBytes nullbytes=%d must be greater than 0", nullbytes)
	}
	if dstPath == "" {
		return fmt.Errorf("error AppendFileBytes dstPath='%s' empty", dstPath)
	}

	// Open destination file in append mode, create if not exists
	dstFile, openErr := os.OpenFile(dstPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0644)
	if openErr != nil {
		return openErr // Return opening error directly
	}
	// Defer Close and handle its error.
	// If err is already set (e.g., from Write or Flush), this deferred Close error will not overwrite it.
	// If err is nil, and Close fails, err will be set to the Close error.
	defer func() {
		if closeErr := dstFile.Close(); closeErr != nil {
			if err == nil { // Only assign closeErr if no other error has occurred
				err = fmt.Errorf("error closing file '%s': %v", dstPath, closeErr)
			}
			// Optional: Log closeErr if err was already set, e.g.:
			// else { log.Printf("AppendFileBytes: additionally failed to close '%s' during error handling: %v", dstPath, closeErr) }
		}
	}()

	writer := bufio.NewWriter(dstFile)
	for i := 0; i < nullbytes; i++ {
		if err = writer.WriteByte(0x00); err != nil {
			// err is assigned (it's the named return), will be returned. Defer will run.
			return err
		}
	}

	// Ensure all buffered data is written to the file
	if err = writer.Flush(); err != nil {
		// err is assigned, will be returned. Defer will run.
		return err
	}

	return nil // If everything is successful, err remains nil (or gets set by defer if Close fails)
} // end func AppendFileBytes

// AppendFile appends (merges) the file contents of srcPath to dstPath.
// If delsrc is true, it deletes the source file after appending.
// If srcPath or dstPath is empty, it returns an error.
// It opens the source file for reading and the destination file in append mode, creating it if it does not exist.
// It reads the source file in chunks and writes them to the destination file.
// If the source file does not exist, it returns an error.
// If the destination file does not exist, it creates a new file.
// If the source file is empty, it does nothing.
func AppendFile(srcPath string, dstPath string, delsrc bool) (err error) {
	if srcPath == "" {
		return fmt.Errorf("error AppendFile srcPath is empty")
	}
	if dstPath == "" {
		return fmt.Errorf("error AppendFile dstPath is empty")
	}

	// Open source file for reading
	srcFile, openSrcErr := os.Open(srcPath)
	if openSrcErr != nil {
		return fmt.Errorf("error AppendFile opening source file '%s': %w", srcPath, openSrcErr)
	}
	defer func() {
		if closeErr := srcFile.Close(); closeErr != nil {
			if err == nil { // Only assign closeErr if no other error has occurred
				err = fmt.Errorf("error AppendFile closing source file '%s': %w", srcPath, closeErr)
			}
			// Optional: Log closeErr if err was already set
			// else { log.Printf("AppendFile: additionally failed to close source '%s' during error handling: %v", srcPath, closeErr) }
		}
	}()

	// Open destination file in append mode, create if not exists
	dstFile, openDstErr := os.OpenFile(dstPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0644)
	if openDstErr != nil {
		return fmt.Errorf("error AppendFile opening destination file '%s': %w", dstPath, openDstErr)
	}
	defer func() {
		if closeErr := dstFile.Close(); closeErr != nil {
			if err == nil { // Only assign closeErr if no other error has occurred
				err = fmt.Errorf("error AppendFile closing destination file '%s': %w", dstPath, closeErr)
			}
			// Optional: Log closeErr if err was already set
			// else { log.Printf("AppendFile: additionally failed to close destination '%s' during error handling: %v", dstPath, closeErr) }
		}
	}()

	// Create a buffer and copy in chunks using io.CopyBuffer for efficiency
	// DefaultYencWriteBuffer is assumed to be defined elsewhere, e.g., const DefaultYencWriteBuffer = 32 * 1024
	buf := make([]byte, DefaultYencWriteBuffer) // Ensure DefaultYencWriteBuffer is a reasonable size
	if _, copyErr := io.CopyBuffer(dstFile, srcFile, buf); copyErr != nil {
		return fmt.Errorf("error AppendFile copying from '%s' to '%s': %w", srcPath, dstPath, copyErr)
	}

	// Ensure all buffered data for dstFile is written to disk before attempting to remove srcFile
	if syncErr := dstFile.Sync(); syncErr != nil {
		return fmt.Errorf("error AppendFile syncing destination file '%s': %w", dstPath, syncErr)
	}

	if delsrc {
		if removeErr := os.Remove(srcPath); removeErr != nil {
			// Assign to err, so it's returned by the named return, and defer for dstFile can still run.
			err = fmt.Errorf("error AppendFile removing source file '%s': %w", srcPath, removeErr)
			return err
		}
	}
	return nil // If everything is successful, err remains nil (or gets set by defers if Close fails)
} // end func AppendFile

func SHA256SumFile(path string) (string, error) {
	// Open the file for reading
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	// Create a SHA-256 hash object
	hash := sha256.New()

	// Copy the file into the hash function
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}

	// Return the hex-encoded checksum
	return strings.ToLower(hex.EncodeToString(hash.Sum(nil))), nil
} // end func SHA256SumFile (written by AI! GPT-4o)

// writeCsvFile writes the fileStat to a CSV file in the current directory.
func (s *SESSION) writeCsvFile() (err error) {
	// not tested since rewrite
	if !cfg.opt.Csv {
		return nil // Not an error, just not enabled
	}
	if s.nzbPath == "" {
		return fmt.Errorf("writeCsvFile: nzbPath is empty, cannot determine CSV filename")
	}

	csvFileName := strings.TrimSuffix(filepath.Base(s.nzbPath), filepath.Ext(filepath.Base(s.nzbPath))) + ".csv"
	f, createErr := os.Create(csvFileName)
	if createErr != nil {
		return fmt.Errorf("writeCsvFile: unable to create csv file '%s': %w", csvFileName, createErr)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			log.Printf("writeCsvFile: error closing csv file '%s': %v", csvFileName, closeErr) // Log the close error regardless
			if err == nil {                                                                    // Only assign closeErr to the return if no other error has occurred
				err = fmt.Errorf("writeCsvFile: error closing csv file '%s': %w", csvFileName, closeErr)
			}
		}
	}()

	log.Println("writing csv file...", csvFileName)      // Added filename to log
	fmt.Printf("Writing csv file '%s'... ", csvFileName) // Added filename to print

	csvWriter := csv.NewWriter(f)

	// Prepare header
	// Make sorted provider name slice
	providers := make([]string, 0, len(s.providerList))
	for _, p := range s.providerList { // More idiomatic loop
		providers = append(providers, p.Name)
	}
	sort.Strings(providers) // Ensure consistent column order

	header := make([]string, len(providers)+2)
	header[0] = "Filename"
	header[1] = "TotalSegments"
	copy(header[2:], providers)

	if writeErr := csvWriter.Write(header); writeErr != nil {
		return fmt.Errorf("writeCsvFile: unable to write header to csv file '%s': %w", csvFileName, writeErr)
	}

	// Write data rows
	// To ensure consistent row order if fileStat is a map, consider sorting keys
	fileNames := make([]string, 0, len(s.fileStat))
	for fn := range s.fileStat {
		fileNames = append(fileNames, fn)
	}
	sort.Strings(fileNames) // Sort filenames for consistent output order

	for _, fileName := range fileNames {
		file := s.fileStat[fileName]
		line := make([]string, len(providers)+2)
		line[0] = fileName
		line[1] = fmt.Sprintf("%d", file.totalSegments) // Use %d for integers
		for i, providerName := range providers {
			if value, ok := file.available[providerName]; ok {
				line[i+2] = fmt.Sprintf("%d", value) // Use %d for integers
			} else {
				line[i+2] = "0"
			}
		}
		if writeErr := csvWriter.Write(line); writeErr != nil {
			return fmt.Errorf("writeCsvFile: unable to write line for '%s' to csv file '%s': %w", fileName, csvFileName, writeErr)
		}
	}

	csvWriter.Flush()
	if flushErr := csvWriter.Error(); flushErr != nil {
		return fmt.Errorf("writeCsvFile: error flushing csv writer for '%s': %w", csvFileName, flushErr)
	}

	fmt.Println("Done.") // Indicate completion for the fmt.Print above
	dlog(cfg.opt.Csv, "writeCsvFile: done for '%s'", csvFileName)
	return nil // err is nil if execution reaches here successfully
} // end func writeCsv

func ConvertSpeed(bytes int64, durationSeconds int64) (kibPerSec int64, mbps float64) {
	if durationSeconds <= 0 {
		return 0, 0
	}

	// KiB/s: binary (1024)
	kibPerSec = bytes / durationSeconds / 1024

	// Mbps: decimal (1000)
	mbps = float64(bytes) * 8 / float64(durationSeconds) / 1_000_000

	return kibPerSec, mbps
} // end func ConvertSpeed (written by AI: GPT-4o)

func SHA256str(astr string) string {
	// string hash func works only with cacheON!
	// only used to create hashs of segment.ID
	// no cache no hash!
	if !cacheON {
		return ""
	}
	ahash := sha256.Sum256([]byte(astr))
	return hex.EncodeToString(ahash[:])
} // end func SHA256str

func DirExists(dir string) bool {
	//dlog("?DirExists dir='%s'", dir)
	info, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return false
		}
		dlog(always, "ERROR DirExists err='%v'", err)
		return false
	}
	return info.IsDir()
} // end func DirExists

func FileExists(File_path string) bool {
	info, err := os.Stat(File_path)
	if err != nil {
		if os.IsNotExist(err) {
			return false
		}
		dlog(always, "ERROR FileExists err='%v'", err)
		return false
	}
	return !info.IsDir()
} // end func FileExists

func Mkdir(dir string) bool {
	err := os.MkdirAll(dir, 0755)
	if err != nil {
		dlog(always, "ERROR Mkdir='%s' err='%v'", dir, err)
		return false
	} else {
		//dlog("CREATED DIR %s", dir)
	}
	return true
} // end func Mkdir

func RunProf() {
	if webProf != "" {
		go Prof.PprofWeb(webProf)
	}
	dlog(always, "Started PprofWeb @ Port :61234")
	go func() {
		time.Sleep(time.Second * 15) // pProf
		runtime.GC()
		time.Sleep(time.Second * 5) // pProf
		//dlog("Prof start capturing cpu profile")
		if _, err := Prof.StartCPUProfile(); err != nil {
			dlog(always, "ERROR Prof.StartCPUProfile err='%v'", err)
			return
		}
		//time.Sleep(time.Second * 120)
		//Prof.StopCPUProfile()
		//dlog("Prof stop capturing cpu/mem profiles")
	}()
	go func() {
		if err := Prof.StartMemProfile(120*time.Second, 20*time.Second); err != nil {
			dlog(always, "ERROR Prof.StartMemProfile err='%v'", err)
		}
	}()
} // end fun RunProf

// cosmetics
func yesno(input bool) string {
	switch input {
	case true:
		return "+++"
	case false:
		return "---"
	}
	return "?"
} // end func yesno

func dlog(logthis bool, format string, a ...any) {
	if !logthis {
		return
	}
	log.Printf(format, a...)
} // end dlog

func GoMutexStatus() {
	if loggedrwmutex.DisableLogging {
		dlog(cfg.opt.Debug, "Mutex: loggedrwmutex.DisableLogging")
		return
	}
	for {
		time.Sleep(time.Millisecond * 5000) // check every N milliseconds
		//c.provider.mux.PrintStatus(cfg.opt.Debug)          // prints mutex status for the provider
		//c.provider.ConnPool.mux.PrintStatus(cfg.opt.Debug) // prints mutex status for the providers connpool
		globalmux.PrintStatus(true) // prints global mutex status for the whole app
		globalmux.Lock()
		if memlim != nil && memlim.mux != nil {
			memlim.mux.PrintStatus(true) // prints memory limit mutex status
		}
		globalmux.Unlock()
	}
}

// RotateFiles renames "name" to "name.old.1", "name.old.1" to "name.old.2", ..., up to maxVersions
// If a version exists, it is shifted up by one. All renames are done in reverse order to avoid overwrites.
func RotateLogFiles(name string, maxVersions int) error {
	if maxVersions < 1 {
		dlog(always, "RotateLogFiles: maxVersions=%d is less than 1, nothing to do", maxVersions)
		return nil
	}
	// Start from the highest version and move backwards
	for i := maxVersions; i >= 1; i-- {
		oldPath := fmt.Sprintf("%s.old.%d", name, i)
		newPath := fmt.Sprintf("%s.old.%d", name, i+1)
		if _, err := os.Stat(oldPath); err == nil {
			if err := os.Rename(oldPath, newPath); err != nil {
				return fmt.Errorf("failed to rename %q to %q: %w", oldPath, newPath, err)
			}
		}
	}
	// Now move the original file to .old.1
	if _, err := os.Stat(name); err == nil {
		if err := os.Rename(name, fmt.Sprintf("%s.old.1", name)); err != nil {
			return fmt.Errorf("failed to rename %q to %q: %w", name, name+".old.1", err)
		}
	}
	return nil
} // end func RotateFiles (written by AI: GPT-4.1)

// logFile is the file LogToFile last opened, closed when the log is switched
// again (each -log session leaked one file descriptor before).
var (
	logFileMu sync.Mutex
	logFile   *os.File
)

// logQuote quotes text a client sent (URL path, file name) for the log, like
// %q: strconv.Quote escapes line breaks and other control characters, so the
// text can't start fake log lines or send terminal escapes. The ReplaceAll
// calls change nothing after Quote; they are the form CodeQL's log-injection
// check recognizes (it can't see %q through dlog).
func logQuote(s string) string {
	q := strconv.Quote(s)
	return strings.ReplaceAll(strings.ReplaceAll(q, "\n", ""), "\r", "")
}

// closeLogFile closes a log file NZBreX no longer writes to. A failed close can
// mean its last lines were lost; that goes to stderr, the log is gone already.
func closeLogFile(f *os.File) {
	if f == nil {
		return
	}
	if err := f.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR closing log file '%s': %v\n", f.Name(), err)
	}
}

func SetLogToTerminal() {
	// Reset log output to the terminal
	logFileMu.Lock()
	log.SetOutput(os.Stdout)
	closeLogFile(logFile)
	logFile = nil
	logFileMu.Unlock()
	dlog(cfg.opt.Debug, "output reset to os.Stdout")
} // end func SetLogToTerminal (written by AI: GPT-4.1)

func LogToFile(filename string, append bool) (err error) {
	// Set log output to the specified file
	var f *os.File
	if append {
		// Open the file in append mode
		f, err = os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	} else {
		// Open the file in overwrite mode
		f, err = os.OpenFile(filename, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	}
	if err != nil {
		dlog(always, "ERROR LogToFile: failed to open log file '%s': %v", filename, err)
		return
	}
	if cfg.opt.Debug {
		SetLogToTerminal()
		dlog(always, "LogToFile: log output set to '%s'", filename)
	}
	logFileMu.Lock()
	log.SetOutput(f)
	closeLogFile(logFile)
	logFile = f
	logFileMu.Unlock()
	return
} // end func LogToFile (written by AI: GPT-4.1)

func DecreaseDLQueueCnt() {
	// this is used to decrease the dlQueueCnt counter
	GCounter.Decr("dlQueueCnt")
}

// The queue counts go up *before* the send (pushDL/pushUP) and back down if the
// channel was full: counted after the send, a fast worker could Decrease first
// (clamped at 0), and the late Increase left the count at 1 for good, so the
// divider never saw an empty queue (plan 7). TOTAL_* count successful pushes.
func IncreaseDLQueueCnt() {
	GCounter.Incr("dlQueueCnt")
	//GCounter.IncrMax("dlQueueCnt", uint64(len(s.segmentList)), "pushDL")       // increment temporary dlQueueCnt counter
	//GCounter.IncrMax("TOTAL_dlQueueCnt", uint64(len(s.segmentList)), "pushDL") // increment TOTAL_dlQueueCnt counter
}

func DecreaseUPQueueCnt() {
	// this is used to decrease the upQueueCnt counter
	GCounter.Decr("upQueueCnt")
}

func IncreaseUPQueueCnt() {
	GCounter.Incr("upQueueCnt")
}

func AdjustMicroSleep(microsleep int64, pushed, todo uint64, lastRunTook time.Duration, min, max int64) int64 {
	// Defensive: avoid division by zero
	if pushed == 0 {
		return max / 3 // our max is 15s so if nothing had been pushed, we sleep 5s
	}

	// Calculate work ratio: how much was done versus remaining
	workRatio := float64(pushed) / float64(todo)

	// Adjust microsleep: if work ratio is low, decrease sleep (work faster); if high, increase sleep (slow down)
	adjustment := int64(float64(lastRunTook.Milliseconds()) * (1.0 - workRatio))

	newSleep := microsleep + adjustment

	// Clamp between min and max
	if newSleep < min {
		newSleep = min
	}
	if newSleep > max {
		newSleep = max
	}
	dlog(cfg.opt.DebugWorker, "AdjustMicroSleep: pushed=%d todo=%d lastRunTook=%s microsleep=%d -> newSleep=%d (min=%d max=%d)", pushed, todo, lastRunTook, microsleep, newSleep, min, max)
	return newSleep
}

// GetImpossibleCloseCaseVariablesToString returns a string representation of the impossible close case variables.
// This is used for debugging purposes to understand the state of the system when an impossible close case occurs.
func GetImpossibleCloseCaseVariablesToString(segm, allOk, done, dead, isdl, indl, inup, isup, checked, dmca, nodl, noup, cached, inretry, inyenc, isyenc, dlQ, upQ, yeQ uint64) string {
	return fmt.Sprintf("segm=%d\n allOk=%d\n done=%d\n dead=%d\n isdl=%d\n indl=%d\n inup=%d\n isup=%d\n checked=%d\n dmca=%d\n nodl=%d\n noup=%d\n cached=%d\n inretry=%d\n inyenc=%d\n isyenc=%d\n dlQ=%d\n upQ=%d\n yeQ=%d\n",
		segm, allOk, done, dead, isdl, indl, inup, isup, checked, dmca, nodl, noup, cached, inretry, inyenc, isyenc, dlQ, upQ, yeQ)
}
