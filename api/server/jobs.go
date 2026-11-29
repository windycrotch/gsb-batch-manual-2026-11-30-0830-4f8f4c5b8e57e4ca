package server

import (
	"database/sql"
	"net/http"
	"strconv"
	"sync"

	"github.com/alfg/openencoder/api/config"
	"github.com/alfg/openencoder/api/data"
	"github.com/alfg/openencoder/api/types"
	"github.com/gin-gonic/gin"
	"github.com/gocraft/work"
	"github.com/rs/xid"
)

type request struct {
	Preset      string `json:"preset" binding:"required"`
	Source      string `json:"source" binding:"required"`
	Destination string `json:"dest" binding:"required"`
}

type updateRequest struct {
	Status string `json:"status"`
}

type response struct {
	Message string     `json:"message"`
	Status  int        `json:"status"`
	Job     *types.Job `json:"job"`
}

// newData returns the data store used by the job handlers. It is a variable so
// tests can substitute an in-memory store.
var newData = data.New

// enqueueJob publishes a job to the worker queue. It is a variable so tests can
// observe (or fail) enqueueing without a Redis server.
var enqueueJob = func(jobJobName string, q work.Q) error {
	_, err := enqueuer.Enqueue(jobJobName, q)
	return err
}

func createJobHandler(c *gin.Context) {
	user, _ := c.Get(JwtIdentityKey)

	// Role check.
	if !isAdminOrOperator(user) {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "unauthorized"})
		return
	}

	// Decode json.
	var json request
	if err := c.ShouldBindJSON(&json); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Create Job and push the work to work queue.
	job := types.Job{
		GUID:        xid.New().String(),
		Preset:      json.Preset,
		Source:      json.Source,
		Destination: json.Destination,
		Status:      types.JobQueued, // Status queued.
	}

	db := newData()
	created := db.Jobs.CreateJob(job)

	// Create the encode relationship.
	ed := types.Encode{
		JobID: created.ID,
		Progress: types.NullFloat64{
			NullFloat64: sql.NullFloat64{
				Float64: 0,
				Valid:   true,
			},
		},
		Probe: types.NullString{
			NullString: sql.NullString{
				String: "{}",
				Valid:  true,
			},
		},
		Options: types.NullString{
			NullString: sql.NullString{
				String: "{}",
				Valid:  true,
			},
		},
	}
	edCreated := db.Jobs.CreateEncode(ed)
	created.EncodeID = edCreated.EncodeID

	// Send to work queue only after the job row exists, so a fast worker can
	// always claim it.
	err := enqueueJob(config.Get().WorkerJobName, work.Q{
		"guid":        job.GUID,
		"preset":      job.Preset,
		"source":      job.Source,
		"destination": job.Destination,
	})
	if err != nil {
		log.Info(err)
	}

	// Create response.
	resp := response{
		Message: "Job created",
		Status:  200,
		Job:     created,
	}
	c.JSON(http.StatusCreated, resp)
}

func getJobsHandler(c *gin.Context) {
	page := c.DefaultQuery("page", "1")
	count := c.DefaultQuery("count", "10")
	pageInt, _ := strconv.Atoi(page)
	countInt, _ := strconv.Atoi(count)

	if page == "0" {
		pageInt = 1
	}

	var wg sync.WaitGroup
	var jobs *[]types.Job
	var jobsCount int

	db := newData()
	wg.Add(1)
	go func() {
		jobs = db.Jobs.GetJobs((pageInt-1)*countInt, countInt)
		wg.Done()
	}()

	wg.Add(1)
	go func() {
		jobsCount = db.Jobs.GetJobsCount()
		wg.Done()
	}()
	wg.Wait()

	c.JSON(http.StatusOK, gin.H{
		"count": jobsCount,
		"items": jobs,
	})
}

func getJobsByIDHandler(c *gin.Context) {
	id := c.Param("id")
	jobInt, _ := strconv.Atoi(id)

	db := newData()
	job, err := db.Jobs.GetJobByID(int64(jobInt))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"status":  http.StatusNotFound,
			"message": "Job does not exist",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status": http.StatusOK,
		"job":    job,
	})
}

func updateJobByIDHandler(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	user, _ := c.Get(JwtIdentityKey)

	// Role check.
	if !isAdminOrOperator(user) {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "unauthorized"})
		return
	}

	// Decode json.
	var json updateRequest
	if err := c.ShouldBindJSON(&json); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	db := newData()
	job, err := db.Jobs.GetJobByID(int64(id))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"status":  http.StatusNotFound,
			"message": "Job does not exist",
		})
		return
	}

	if json.Status == "" {
		// Nothing to change. Return the current job unchanged.
		c.JSON(http.StatusOK, job)
		return
	}

	if !types.IsValidStatus(json.Status) {
		c.JSON(http.StatusBadRequest, gin.H{
			"status":  http.StatusBadRequest,
			"message": "Invalid job status",
		})
		return
	}

	// Only legal lifecycle transitions are accepted. In particular a running
	// job can not jump straight to completed and a cancelled/completed job can
	// not be rewritten by a manual update.
	if !types.CanTransition(job.Status, json.Status) {
		c.JSON(http.StatusConflict, gin.H{
			"status":         http.StatusConflict,
			"message":        "Invalid job status transition",
			"current_status": job.Status,
		})
		return
	}

	if job.Status != json.Status {
		applied, err := db.Jobs.UpdateJobStatusGuardedByID(job.ID, job.Status, json.Status)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{
				"status":  http.StatusInternalServerError,
				"message": err.Error(),
			})
			return
		}
		if !applied {
			// The job changed between the read and the write. Report a
			// conflict instead of silently overwriting the newer state.
			c.JSON(http.StatusConflict, gin.H{
				"status":  http.StatusConflict,
				"message": "Job status changed concurrently",
			})
			return
		}

		// A manual move to a non-terminal status invalidates any execution that
		// still believes it owns the job, so it can not keep writing progress.
		if !types.IsTerminalStatus(json.Status) {
			if err := db.Jobs.ResetJobRunByGUID(job.GUID); err != nil {
				log.Error(err)
			}
		}
	}

	updatedJob, err := db.Jobs.GetJobByID(int64(id))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"status":  http.StatusInternalServerError,
			"message": err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, updatedJob)
}

func getJobStatusByIDHandler(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))

	// Update status.
	db := newData()
	status, _ := db.Jobs.GetJobStatusByID(int64(id))

	c.JSON(http.StatusOK, gin.H{
		"status":     http.StatusOK,
		"job_status": status,
	})
}

func cancelJobByIDHandler(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	user, _ := c.Get(JwtIdentityKey)

	// Role check.
	if !isAdminOrOperator(user) {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "unauthorized"})
		return
	}

	db := newData()
	if _, err := db.Jobs.GetJobByID(int64(id)); err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"status":  http.StatusNotFound,
			"message": "Job does not exist",
		})
		return
	}

	// Mark the job cancelled. The running execution observes the request on its
	// next poll or guarded write and stops the active stage. Cancelling a job
	// that is already terminal is a successful no-op: the status is left
	// unchanged and no new execution is started.
	changed, err := db.Jobs.RequestJobCancelByID(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"status":  http.StatusInternalServerError,
			"message": err.Error(),
		})
		return
	}

	status, _ := db.Jobs.GetJobStatusByID(int64(id))
	c.JSON(http.StatusOK, gin.H{
		"status":     http.StatusOK,
		"cancelled":  changed,
		"job_status": status,
	})
}

func restartJobByIDHandler(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	user, _ := c.Get(JwtIdentityKey)

	// Role check.
	if !isAdminOrOperator(user) {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "unauthorized"})
		return
	}

	db := newData()
	job, err := db.Jobs.GetJobByID(int64(id))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"status":  http.StatusNotFound,
			"message": "Job does not exist",
		})
		return
	}

	// Only stopped jobs can be restarted. Restarting a queued or running job
	// would deliver a second queue message while the old execution is still
	// writing, which is exactly the split-brain this lifecycle forbids.
	if !types.CanRestart(job.Status) {
		c.JSON(http.StatusConflict, gin.H{
			"status":         http.StatusConflict,
			"message":        "Job is not in a restartable state",
			"current_status": job.Status,
		})
		return
	}

	// Prepare the job for a new execution: clear the run binding, reset
	// progress and move it back to queued. Any late write from the previous
	// execution is rejected because its run id no longer matches.
	restarted, err := db.Jobs.RestartJobRunByGUID(job.GUID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"status":  http.StatusInternalServerError,
			"message": err.Error(),
		})
		return
	}
	if !restarted {
		// The job moved out of a restartable state between the read and the
		// write (for example it was cancelled and restarted concurrently).
		c.JSON(http.StatusConflict, gin.H{
			"status":  http.StatusConflict,
			"message": "Job is not in a restartable state",
		})
		return
	}

	// Send back to work queue for exactly one new execution.
	err = enqueueJob(config.Get().WorkerJobName, work.Q{
		"guid":        job.GUID,
		"preset":      job.Preset,
		"source":      job.Source,
		"destination": job.Destination,
	})
	if err != nil {
		log.Error(err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"status":  http.StatusInternalServerError,
			"message": "Failed to enqueue job",
		})
		return
	}

	status, _ := db.Jobs.GetJobStatusByID(int64(id))
	c.JSON(http.StatusOK, gin.H{
		"status":     http.StatusOK,
		"job_status": status,
	})
}
