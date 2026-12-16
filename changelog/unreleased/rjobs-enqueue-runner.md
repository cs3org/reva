Bugfix: rjobs: enqueue: select runner who registered job

When reva had multiple daemons that register jobs (each with their own stream), 
`invoke` does not know on which runner to run this job. With this change, we 
prefer the runner that registered the job.

https://github.com/cs3org/reva/pull/6123