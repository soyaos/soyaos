package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"slices"
)

//go:embed samples.json
var samples []byte

type pod struct {
	Ready    bool
	Waiting  string
	Restarts []int
}

type snapshot struct {
	Cluster, Namespace string
	Deployment         struct{ Desired, Available int }
	ReplicaSetReady    int
	Pods               []pod
	PodsError          string
	Events             []string
}

const missing = "未知｜依据：缺少完整状态或事件｜建议：核对样例范围和采集时间｜未知项：应用健康状态"

func diagnose(s snapshot) string {
	if s.Cluster == "" && s.Namespace == "" {
		return missing
	}
	if s.Cluster != "demo-cluster" || s.Namespace != "demo-app" {
		return "未知｜依据：超出授权范围｜建议：核对集群和命名空间别名｜未知项：应用健康状态"
	}
	if s.PodsError == "Forbidden" {
		return "未知｜依据：读取 Pod 返回 Forbidden｜建议：核对 Pod 读取权限｜未知项：Pod 就绪情况与应用健康状态"
	}
	d := s.Deployment
	if s.PodsError != "" || d.Desired <= 0 || len(s.Pods) != d.Desired || s.Events == nil {
		return missing
	}
	ready := 0
	for _, p := range s.Pods {
		switch p.Waiting {
		case "ImagePullBackOff":
			evidence := "Pod ImagePullBackOff"
			if slices.Contains(s.Events, "Failed to pull image") {
				evidence += "，事件 Failed to pull image"
			}
			return "异常｜镜像拉取退避｜依据：" + evidence + "｜建议：核对镜像地址和仓库访问权限｜未知项：拉取失败的具体原因"
		case "CrashLoopBackOff":
			evidence := "Pod CrashLoopBackOff"
			if n := len(p.Restarts); n >= 2 && p.Restarts[n-1] > p.Restarts[n-2] {
				evidence += fmt.Sprintf("，重启次数从 %d 增至 %d", p.Restarts[n-2], p.Restarts[n-1])
			}
			return "异常｜容器反复重启｜依据：" + evidence + "｜建议：核对退出状态和启动配置｜未知项：退出原因"
		case "":
			if p.Ready {
				ready++
			}
		}
	}
	evidence := fmt.Sprintf("Deployment 可用/期望 %d/%d，ReplicaSet 就绪 %d，Pod Ready %d/%d", d.Available, d.Desired, s.ReplicaSetReady, ready, len(s.Pods))
	if d.Available != d.Desired || s.ReplicaSetReady != d.Desired || ready != d.Desired || len(s.Events) != 0 {
		return "未知｜依据：" + evidence + "，未满足健康条件｜建议：核对副本状态和异常事件｜未知项：具体原因"
	}
	return "健康｜依据：" + evidence + "，无异常事件｜建议：继续观察就绪情况｜未知项：业务可用性"
}

func main() {
	if os.Getenv("SOYA_MOON_MODE") != "dry-run" {
		os.Exit(2)
	}
	var cases []snapshot
	if json.Unmarshal(samples, &cases) != nil || len(cases) == 0 {
		os.Exit(1)
	}
	for i, s := range cases {
		fmt.Printf("样例 %d｜%s\n", i+1, diagnose(s))
	}
}
