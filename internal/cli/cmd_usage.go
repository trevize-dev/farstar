package cli

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
)

func usageCommands() []*command {
	return []*command{
		{
			name:  "usage",
			short: "Show how much sandbox time was used",
			long: `Reports the time sandboxes spent started within a period, in total and per
provider connection, and how many sandboxes were started at any point in it.
Stopped time does not count.

The period defaults to the last 30 days. --since takes a length of time back
from now, such as 7d, 2w or 36h. --start and --end take RFC 3339 times such as
2026-01-01T00:00:00Z; the start is inclusive and the end exclusive. With only
--end, the period is the 30 days before it.

--json prints the usage in seconds (sandbox_seconds), as the API returns it.`,
			example: "farstar usage --since 7d\nfarstar usage --start 2026-01-01T00:00:00Z --end 2026-02-01T00:00:00Z --json",
			run:     runUsage,
		},
	}
}

// parseSince parses a length of time for --since. On top of what
// time.ParseDuration accepts it takes whole days and weeks, such as 30d or
// 2w, because usage periods are rarely thought of in hours.
func parseSince(s string) (time.Duration, error) {
	unit := time.Duration(0)
	switch {
	case strings.HasSuffix(s, "d"):
		unit = 24 * time.Hour
	case strings.HasSuffix(s, "w"):
		unit = 7 * 24 * time.Hour
	}
	var d time.Duration
	if unit != 0 {
		n, err := strconv.ParseFloat(s[:len(s)-1], 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n > float64(1<<62)/float64(unit) {
			return 0, usagef("--since %q is not a length of time such as 30d, 2w or 36h", s)
		}
		d = time.Duration(n * float64(unit))
	} else {
		var err error
		if d, err = time.ParseDuration(s); err != nil {
			return 0, usagef("--since %q is not a length of time such as 30d, 2w or 36h", s)
		}
	}
	if d <= 0 {
		return 0, usagef("--since must be positive")
	}
	return d, nil
}

// parseUsageTime parses the value of --start or --end.
func parseUsageTime(flagName, s string) (*timestamppb.Timestamp, error) {
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, usagef("--%s %q is not an RFC 3339 time such as 2026-01-01T00:00:00Z", flagName, s)
	}
	return timestamppb.New(t), nil
}

// sandboxHours renders sandbox-seconds as hours with two decimals, so that a
// sandbox that ran for a minute still shows up.
func sandboxHours(seconds int64) string {
	return strconv.FormatFloat(float64(seconds)/3600, 'f', 2, 64)
}

func runUsage(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	since := fs.String("since", "", "Report the period of this `duration` up to now, such as 30d, 2w or 36h (default 30d)")
	start := fs.String("start", "", "Start of the period, inclusive, as an RFC 3339 `time`")
	end := fs.String("end", "", "End of the period, exclusive, as an RFC 3339 `time` (default: now)")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	if *since != "" && (*start != "" || *end != "") {
		return usagef("--since cannot be combined with --start and --end")
	}
	req := &farstarv1.GetUsageRequest{}
	if *since != "" {
		d, err := parseSince(*since)
		if err != nil {
			return err
		}
		req.Start = timestamppb.New(time.Now().Add(-d))
	}
	if req.Start == nil {
		if req.Start, err = parseUsageTime("start", *start); err != nil {
			return err
		}
	}
	if req.End, err = parseUsageTime("end", *end); err != nil {
		return err
	}
	if req.Start != nil && req.End != nil && !req.Start.AsTime().Before(req.End.AsTime()) {
		return usagef("--start must be before --end")
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	resp, err := api.usage.GetUsage(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	u := resp.Msg
	fmt.Fprintf(a.stdout, "Period:  %s to %s\n", fmtTime(u.GetStart()), fmtTime(u.GetEnd()))
	fmt.Fprintf(a.stdout, "Total:   %s sandbox-hours, %d sandboxes\n", sandboxHours(u.GetSandboxSeconds()), u.GetSandboxes())
	if len(u.GetConnections()) == 0 {
		return nil
	}
	names := a.connectionNames(ctx, api)
	rows := make([][]string, 0, len(u.GetConnections()))
	for _, cu := range u.GetConnections() {
		name := names[cu.GetConnectionId()]
		if name == "" {
			// A connection that was removed since still has usage.
			name = orDash(cu.GetConnectionId())
		}
		rows = append(rows, []string{name, orDash(cu.GetProvider()), sandboxHours(cu.GetSandboxSeconds()), fmt.Sprint(cu.GetSandboxes())})
	}
	fmt.Fprintln(a.stdout)
	a.table([]string{"CONNECTION", "PROVIDER", "HOURS", "SANDBOXES"}, rows)
	return nil
}

// connectionNames maps connection IDs to names for display. It returns an
// empty map when the connections cannot be listed: the caller then shows IDs.
func (a *app) connectionNames(ctx context.Context, api *api) map[string]string {
	names := map[string]string{}
	resp, err := api.connections.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{}))
	if err != nil {
		return names
	}
	for _, conn := range resp.Msg.GetConnections() {
		names[conn.GetId()] = conn.GetName()
	}
	return names
}
