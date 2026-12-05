package store

import (
	"database/sql"
	"strings"
)

// Measurement is a row of measurements; the metrics may be NULL.
type Measurement struct {
	TS                                       int64
	Latency, Jitter, Loss, DNSLatency, Score *float64
}

// Speedtest is a row of speedtests.
type Speedtest struct {
	TS                                        int64
	PingMS, DownMbps, UpMbps                  *float64
	ServerID, ServerName, ServerHost          *string
	ServerCountry, RequestedServerID, Backend *string
}

func nf(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

// InsertMeasurement stores one cycle's averages.
func (s *Store) InsertMeasurement(m Measurement) error {
	_, err := s.W.Exec(`INSERT INTO measurements (ts, avg_latency_ms, avg_jitter_ms, avg_loss_pct, avg_dns_latency_ms, score)
        VALUES (?, ?, ?, ?, ?, ?)`, m.TS, nf(m.Latency), nf(m.Jitter), nf(m.Loss), nf(m.DNSLatency), nf(m.Score))
	return err
}

// InsertDNS stores the per-server DNS latencies of one cycle in one transaction.
func (s *Store) InsertDNS(ts int64, byServer map[string]float64) error {
	if len(byServer) == 0 {
		return nil
	}
	tx, err := s.W.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for ip, lat := range byServer {
		if _, err := tx.Exec("INSERT INTO dns_measurements (ts, server_ip, latency_ms) VALUES (?, ?, ?)", ts, ip, lat); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func scanMeasurements(rows *sql.Rows) ([]Measurement, error) {
	defer rows.Close()
	var out []Measurement
	for rows.Next() {
		var m Measurement
		var a, b, c, d, e sql.NullFloat64
		if err := rows.Scan(&m.TS, &a, &b, &c, &d, &e); err != nil {
			return nil, err
		}
		m.Latency, m.Jitter, m.Loss, m.DNSLatency, m.Score = fp(a), fp(b), fp(c), fp(d), fp(e)
		out = append(out, m)
	}
	return out, rows.Err()
}

func fp(n sql.NullFloat64) *float64 {
	if !n.Valid {
		return nil
	}
	v := n.Float64
	return &v
}

func sp(n sql.NullString) *string {
	if !n.Valid {
		return nil
	}
	v := n.String
	return &v
}

const measurementCols = "ts, avg_latency_ms, avg_jitter_ms, avg_loss_pct, avg_dns_latency_ms, score"

// FetchRecent returns the newest limit rows, oldest first.
func (s *Store) FetchRecent(limit int) ([]Measurement, error) {
	rows, err := s.R.Query("SELECT "+measurementCols+" FROM measurements ORDER BY ts DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	out, err := scanMeasurements(rows)
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, err
}

// FetchLatest returns the newest row or nil.
func (s *Store) FetchLatest() (*Measurement, error) {
	rows, err := s.R.Query("SELECT " + measurementCols + " FROM measurements ORDER BY ts DESC LIMIT 1")
	if err != nil {
		return nil, err
	}
	out, err := scanMeasurements(rows)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return &out[0], nil
}

// FetchDNSForTimestamps maps ts -> {server_ip: latency}. Long lists are queried in chunks (SQLite limits the variables).
func (s *Store) FetchDNSForTimestamps(tsList []int64) (map[int64]map[string]*float64, error) {
	out := map[int64]map[string]*float64{}
	const chunk = 900
	for i := 0; i < len(tsList); i += chunk {
		part := tsList[i:min(i+chunk, len(tsList))]
		args := make([]any, len(part))
		for k, v := range part {
			args[k] = v
		}
		rows, err := s.R.Query("SELECT ts, server_ip, latency_ms FROM dns_measurements WHERE ts IN ("+strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var ts int64
			var ip string
			var lat sql.NullFloat64
			if err := rows.Scan(&ts, &ip, &lat); err != nil {
				rows.Close()
				return nil, err
			}
			if out[ts] == nil {
				out[ts] = map[string]*float64{}
			}
			out[ts][ip] = fp(lat)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// InsertSpeedtest stores a result.
func (s *Store) InsertSpeedtest(t Speedtest) error {
	_, err := s.W.Exec(`INSERT INTO speedtests (ts, ping_ms, download_mbps, upload_mbps, server_id, server_name, server_host,
        server_country, requested_server_id, backend) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.TS, nf(t.PingMS), nf(t.DownMbps), nf(t.UpMbps), ns(t.ServerID), ns(t.ServerName), ns(t.ServerHost),
		ns(t.ServerCountry), ns(t.RequestedServerID), ns(t.Backend))
	return err
}

func ns(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

const speedtestCols = `ts, ping_ms, download_mbps, upload_mbps, server_id, server_name, server_host, server_country,
        requested_server_id, backend`

func scanSpeedtests(rows *sql.Rows) ([]Speedtest, error) {
	defer rows.Close()
	var out []Speedtest
	for rows.Next() {
		var t Speedtest
		var p, d, u sql.NullFloat64
		var id, name, host, country, req, backend sql.NullString
		if err := rows.Scan(&t.TS, &p, &d, &u, &id, &name, &host, &country, &req, &backend); err != nil {
			return nil, err
		}
		t.PingMS, t.DownMbps, t.UpMbps = fp(p), fp(d), fp(u)
		t.ServerID, t.ServerName, t.ServerHost, t.ServerCountry, t.RequestedServerID, t.Backend = sp(id), sp(name), sp(host), sp(country), sp(req), sp(backend)
		out = append(out, t)
	}
	return out, rows.Err()
}

// FetchSpeedtests returns the newest limit results, oldest first.
func (s *Store) FetchSpeedtests(limit int) ([]Speedtest, error) {
	rows, err := s.R.Query("SELECT "+speedtestCols+" FROM speedtests ORDER BY ts DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	out, err := scanSpeedtests(rows)
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, err
}

// FetchLatestSpeedtest returns the newest result or nil.
func (s *Store) FetchLatestSpeedtest() (*Speedtest, error) {
	rows, err := s.R.Query("SELECT " + speedtestCols + " FROM speedtests ORDER BY ts DESC LIMIT 1")
	if err != nil {
		return nil, err
	}
	out, err := scanSpeedtests(rows)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return &out[0], nil
}
