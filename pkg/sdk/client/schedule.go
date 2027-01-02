package client

import (
	"context"
	"errors"
	"time"
)

// CreateScheduleOptions configures CreateSchedule. Mirrors schema/tasks.zap
// Schedule / ScheduleSpec / ScheduleAction.
type CreateScheduleOptions struct {
	ID string

	// Spec: use either Cron expressions OR a single Interval.
	CronExpressions []string
	Interval        time.Duration
	StartTime       time.Time
	EndTime         time.Time
	Jitter          time.Duration
	Timezone        string

	// Action: the workflow to start on each tick.
	WorkflowID   string
	WorkflowType string
	TaskQueue    string
	Input        []any

	Paused bool
}

// Schedule mirrors schema/tasks.zap Schedule.
type Schedule struct {
	ID     string
	Spec   ScheduleSpec
	Action ScheduleAction
	Paused bool
}

// ScheduleSpec mirrors schema/tasks.zap ScheduleSpec. The server applies Cron
// and Interval; the other fields are not sent.
type ScheduleSpec struct {
	Cron      []string
	Interval  time.Duration
	StartTime time.Time
	EndTime   time.Time
	Jitter    time.Duration
	Timezone  string
}

// ScheduleAction mirrors schema/tasks.zap ScheduleAction. WorkflowID is not
// sent: the server names each fired run.
type ScheduleAction struct {
	WorkflowID   string
	WorkflowType string
	TaskQueue    string
	Input        []any
}

// ListSchedulesResponse is returned by ListSchedules.
type ListSchedulesResponse struct {
	Schedules     []Schedule
	NextPageToken []byte
}

// UpdateScheduleOptions carries the new schedule definition.
type UpdateScheduleOptions struct {
	ID       string
	Schedule Schedule
}

// DescribeScheduleResponse is returned by DescribeSchedule.
type DescribeScheduleResponse struct {
	Schedule Schedule
	Info     ScheduleInfo
}

// ScheduleInfo carries runtime state for a schedule. The server does not
// report it.
type ScheduleInfo struct {
	ActionCount        int64
	MissedCatchupCount int64
	OverlapSkipped     int64
	BufferDropped      int64
	BufferSize         int64
	RunningWorkflows   []ScheduleListEntry
}

// ScheduleListEntry identifies one running workflow started by a schedule.
type ScheduleListEntry struct {
	WorkflowID string
	RunID      string
}

// CreateSchedule implements Client.
func (c *clientImpl) CreateSchedule(ctx context.Context, opts CreateScheduleOptions) error {
	if opts.ID == "" {
		return errors.New("hanzo/tasks/client: schedule ID is required")
	}
	if opts.WorkflowType == "" {
		return errors.New("hanzo/tasks/client: schedule action WorkflowType is required")
	}
	if opts.TaskQueue == "" {
		return errors.New("hanzo/tasks/client: schedule action TaskQueue is required")
	}
	if len(opts.CronExpressions) == 0 && opts.Interval == 0 {
		return errors.New("hanzo/tasks/client: schedule spec needs CronExpressions or Interval")
	}

	return c.roundTrip(ctx, opCreateSchedule, &ScheduleRequest{
		Namespace:  c.namespace,
		ScheduleID: opts.ID,
		Schedule: Schedule{
			ID:   opts.ID,
			Spec: ScheduleSpec{Cron: opts.CronExpressions, Interval: opts.Interval},
			Action: ScheduleAction{
				WorkflowType: opts.WorkflowType,
				TaskQueue:    opts.TaskQueue,
				Input:        opts.Input,
			},
			Paused: opts.Paused,
		},
	}, nil)
}

// ListSchedules implements Client.
func (c *clientImpl) ListSchedules(ctx context.Context, pageSize int32, nextPageToken []byte) (*ListSchedulesResponse, error) {
	var resp ListSchedulesResponse
	req := &NamespaceRequest{Namespace: c.namespace}
	if err := c.roundTrip(ctx, opListSchedules, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DeleteSchedule implements Client.
func (c *clientImpl) DeleteSchedule(ctx context.Context, scheduleID string) error {
	if scheduleID == "" {
		return errors.New("hanzo/tasks/client: schedule ID is required")
	}
	return c.roundTrip(ctx, opDeleteSchedule, &ScheduleRequest{
		Namespace:  c.namespace,
		ScheduleID: scheduleID,
	}, nil)
}

// PauseSchedule implements Client.
func (c *clientImpl) PauseSchedule(ctx context.Context, scheduleID string, paused bool) error {
	if scheduleID == "" {
		return errors.New("hanzo/tasks/client: schedule ID is required")
	}
	return c.roundTrip(ctx, opPauseSchedule, &ScheduleRequest{
		Namespace:  c.namespace,
		ScheduleID: scheduleID,
		Paused:     paused,
	}, nil)
}

// UnpauseSchedule resumes a paused schedule. Sugar over PauseSchedule.
func (c *clientImpl) UnpauseSchedule(ctx context.Context, scheduleID string) error {
	return c.PauseSchedule(ctx, scheduleID, false)
}

// UpdateSchedule replaces the schedule definition for scheduleID. The
// schedule's spec / action / paused flag are taken from opts.Schedule;
// every field is replaced (partial updates are not supported on the v1
// wire — same shape as upstream UpdateSchedule).
func (c *clientImpl) UpdateSchedule(ctx context.Context, opts UpdateScheduleOptions) error {
	if opts.ID == "" {
		return errors.New("hanzo/tasks/client: schedule ID is required")
	}
	return c.roundTrip(ctx, opUpdateSchedule, &ScheduleRequest{
		Namespace:  c.namespace,
		ScheduleID: opts.ID,
		Schedule:   opts.Schedule,
	}, nil)
}

// TriggerSchedule fires the schedule once immediately, ignoring its
// spec. The server has no overlap policy, so overlapPolicy is not sent.
func (c *clientImpl) TriggerSchedule(ctx context.Context, scheduleID, overlapPolicy string) error {
	if scheduleID == "" {
		return errors.New("hanzo/tasks/client: schedule ID is required")
	}
	return c.roundTrip(ctx, opTriggerSchedule, &ScheduleRequest{
		Namespace:  c.namespace,
		ScheduleID: scheduleID,
	}, nil)
}

// DescribeSchedule returns the current definition + runtime info for a
// schedule.
func (c *clientImpl) DescribeSchedule(ctx context.Context, scheduleID string) (*DescribeScheduleResponse, error) {
	if scheduleID == "" {
		return nil, errors.New("hanzo/tasks/client: schedule ID is required")
	}
	var resp DescribeScheduleResponse
	if err := c.roundTrip(ctx, opDescribeSchedule, &ScheduleRequest{
		Namespace:  c.namespace,
		ScheduleID: scheduleID,
	}, &resp.Schedule); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Health implements Client.
func (c *clientImpl) Health(ctx context.Context) (service, status string, err error) {
	resp, herr := c.CheckHealth(ctx, nil)
	if herr != nil {
		return "", "", herr
	}
	return resp.Service, resp.Status, nil
}

// CheckHealth implements Client. Backed by opcode 0x0090. A nil req is
// treated as an empty request.
func (c *clientImpl) CheckHealth(ctx context.Context, req *CheckHealthRequest) (*CheckHealthResponse, error) {
	if req == nil {
		req = &CheckHealthRequest{}
	}
	_ = req // no fields yet
	var resp CheckHealthResponse
	if err := c.roundTrip(ctx, opHealth, &NamespaceRequest{}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
