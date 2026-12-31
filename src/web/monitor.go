package web

import (
	"arx/src/catalog"
	"arx/src/docker"
)

type snapshot map[int64][]docker.Container

// hasContainers tells if a page shows the containers of a service in this
// state. Only this function knows the states: the page of a service asks
// Docker for nothing when it shows nothing.
func hasContainers(state string) bool {
	return state != "Draft" && state != "Deploying" && state != "Deleting"
}

func (s snapshot) For(service catalog.Service) []docker.Container {
	if !hasContainers(service.State) {
		return nil
	}
	if s == nil {
		return []docker.Container{{State: "Unknown"}}
	}
	containers := s[service.RunID]
	if len(containers) == 0 {
		return []docker.Container{{State: "No container"}}
	}
	if service.State == "Stopped" {
		for i, c := range containers {
			if c.State == "exited" {
				containers[i].State = "Stopped"
			}
		}
	}
	return containers
}
