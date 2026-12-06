package handler

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

const syoboiProgramCountLimit = 48

var syoboiJapan = time.FixedZone("JST", 9*60*60)

type syoboiEpisodeBroadcast struct {
	Timestamp   time.Time `json:"timestamp"`
	Description string    `json:"description,omitempty"`
}

type syoboiXMLResult struct {
	Code int `xml:"Code"`
}

func (h *syoboiHandler) getProgramBatch(w http.ResponseWriter, r *http.Request) {
	tid := positiveID(chi.URLParam(r, "tid"))
	counts := strings.Split(r.URL.Query().Get("counts"), ",")
	if tid == "" || len(counts) > syoboiProgramCountLimit {
		http.Error(w, "provide a positive TID and up to 48 episode counts", http.StatusBadRequest)
		return
	}
	var wanted []int64
	for _, count := range counts {
		id := positiveID(count)
		if id == "" {
			http.Error(w, "episode counts must be positive integers", http.StatusBadRequest)
			return
		}
		n, _ := strconv.ParseInt(id, 10, 64)
		wanted = append(wanted, n)
	}
	slices.Sort(wanted)
	wanted = slices.Compact(wanted)
	ctx, cancel := syoboiLookupContext(r)
	defer cancel()
	programs, err := h.programBatch(ctx, tid, wanted)
	if err != nil {
		writeSyoboiLookupError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(programs)
}

var errSyoboiProgramsTruncated = errors.New("Syoboi returned the maximum number of broadcasts")

func (h *syoboiHandler) programBatch(ctx context.Context, tid string, counts []int64) ([]byte, error) {
	query := url.Values{
		"Command": {"ProgLookup"},
		"TID":     {tid},
		"Count":   {syoboiIDs(counts)},
		"JOIN":    {"SubTitles"},
		"Fields":  {"TID,Count,StTime,ProgComment,SubTitle,STSubTitle,Deleted"},
	}
	body, err := h.request(ctx, "program_batch", syoboiTitleEndpoint+"?"+query.Encode(), "application/xml", nil, func(body []byte) ([]byte, error) {
		return parseSyoboiPrograms(body, tid, counts)
	})
	if len(counts) == 1 || !errors.Is(err, errSyoboiProgramsTruncated) && !errors.Is(err, errSyoboiResponseTooLarge) {
		return body, err
	}
	programs := make(map[int64]syoboiEpisodeBroadcast)
	for _, half := range [][]int64{counts[:len(counts)/2], counts[len(counts)/2:]} {
		part, err := h.programBatch(ctx, tid, half)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(part, &programs); err != nil {
			return nil, err
		}
	}
	return json.Marshal(programs)
}

func parseSyoboiPrograms(body []byte, tid string, counts []int64) ([]byte, error) {
	var data struct {
		XMLName xml.Name        `xml:"ProgLookupResponse"`
		Result  syoboiXMLResult `xml:"Result"`
		Items   []struct {
			ID             int64  `xml:"id,attr"`
			PID            int64  `xml:"PID"`
			TID            string `xml:"TID"`
			Count          int64  `xml:"Count"`
			Start          string `xml:"StTime"`
			Deleted        int    `xml:"Deleted"`
			Comment        string `xml:"ProgComment"`
			Subtitle       string `xml:"SubTitle"`
			CommonSubtitle string `xml:"STSubTitle"`
		} `xml:"ProgItems>ProgItem"`
	}
	if err := xml.Unmarshal(body, &data); err != nil {
		return nil, err
	}
	programs := make(map[int64]syoboiEpisodeBroadcast)
	switch data.Result.Code {
	case http.StatusNotFound:
		return json.Marshal(programs)
	case 0, http.StatusOK:
	default:
		return nil, errors.New("invalid Syoboi broadcast result")
	}
	if len(data.Items) >= 5000 {
		return nil, errSyoboiProgramsTruncated
	}
	pids := make(map[int64]int64)
	for _, item := range data.Items {
		if item.TID != tid || item.Deleted != 0 || !slices.Contains(counts, item.Count) {
			continue
		}
		pid := max(item.PID, item.ID)
		if current, ok := pids[item.Count]; ok && current <= pid {
			continue
		}
		start, err := time.ParseInLocation("2006-01-02 15:04:05", item.Start, syoboiJapan)
		if err != nil {
			continue
		}
		pids[item.Count] = pid
		description := strings.TrimSpace(item.Comment)
		if description == "" {
			description = strings.TrimSpace(item.Subtitle)
		}
		if description == "" {
			description = strings.TrimSpace(item.CommonSubtitle)
		}
		programs[item.Count] = syoboiEpisodeBroadcast{Timestamp: start.UTC(), Description: description}
	}
	return json.Marshal(programs)
}

func syoboiIDs(ids []int64) string {
	values := make([]string, 0, len(ids))
	for _, id := range ids {
		values = append(values, strconv.FormatInt(id, 10))
	}
	return strings.Join(values, ",")
}
