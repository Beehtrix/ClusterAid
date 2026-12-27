// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/hetznercloud/hcloud-go/hcloud"
	"k8c.io/kubeone/pkg/executor"
	kubeonessh "k8c.io/kubeone/pkg/ssh"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

const controlPlaneSSHTimeout = 10 * time.Second

// ControlPlaneServer is a control-plane server of the cluster, whether it runs or not.
type ControlPlaneServer struct {
	Name string

	// PublicIP is empty when the server has none.
	PublicIP string

	// PrivateIP is reached through Gateway, the NAT gateway's public IP. Both can be empty.
	PrivateIP, Gateway string

	// Off is what Hetzner Cloud says. PowerKnown is false for a bare-metal server.
	Off, PowerKnown bool
}

// ControlPlaneServers lists the cluster's control-plane servers: the ones Cluster API made on
// Hetzner Cloud, or the bare-metal ones in general.yaml.
func (h *Hetzner) ControlPlaneServers(ctx context.Context, cluster string) ([]ControlPlaneServer, error) {
	if config.ControlPlaneInHetznerBareMetal() {
		return h.bareMetalControlPlaneServers()
	}

	servers, err := h.hcloudClient.Server.AllWithOpts(ctx, hcloud.ServerListOpts{
		ListOpts: withPageSize(hcloud.ListOpts{LabelSelector: controlPlaneLBTargetSelector(cluster)}),
	})
	if err != nil {
		return nil, fmt.Errorf("listing the control-plane servers of %s: %w", cluster, err)
	}
	gateway, _, err := h.hcloudClient.Server.GetByName(ctx, natGatewayName(cluster))
	if err != nil {
		return nil, fmt.Errorf("looking for the NAT gateway of %s: %w", cluster, err)
	}

	var found []ControlPlaneServer
	for _, server := range servers {
		controlPlane := ControlPlaneServer{
			Name: server.Name, PublicIP: publicIPv4(server), PowerKnown: true,
			Off: server.Status == hcloud.ServerStatusOff,
		}
		if len(server.PrivateNet) > 0 && gateway != nil {
			controlPlane.PrivateIP, controlPlane.Gateway = server.PrivateNet[0].IP.String(), publicIPv4(gateway)
		}
		found = append(found, controlPlane)
	}
	return found, nil
}

func (h *Hetzner) bareMetalControlPlaneServers() ([]ControlPlaneServer, error) {
	var found []ControlPlaneServer
	for _, host := range config.ParsedGeneralConfig.Cloud.Hetzner.ControlPlane.BareMetal.BareMetalHosts {
		address, err := h.getHetznerBareMetalServerIP(host.ServerID)
		if err != nil {
			return nil, err
		}
		found = append(found, ControlPlaneServer{Name: host.ServerID, PublicIP: address})
	}
	return found, nil
}

func publicIPv4(server *hcloud.Server) string {
	if server.PublicNet.IPv4.IP == nil || server.PublicNet.IPv4.IP.IsUnspecified() {
		return ""
	}
	return server.PublicNet.IPv4.IP.String()
}

// openControlPlaneSSH opens one SSH connection. Tests replace it.
var openControlPlaneSSH = func(ctx context.Context, opts kubeonessh.Opts) (executor.Interface, error) {
	return kubeonessh.NewConnection(kubeonessh.NewConnector(ctx), opts)
}

// ConnectToControlPlaneServer opens an SSH connection as root: to the server's public address, or
// else to its private one through the NAT gateway.
func (h *Hetzner) ConnectToControlPlaneServer(ctx context.Context, server ControlPlaneServer) (executor.Interface, error) {
	privateKey := config.ParsedGeneralConfig.Cloud.Hetzner.SSHKeyPair.PrivateKey
	opts := kubeonessh.Opts{
		Context:     ctx,
		Port:        22,
		Username:    "root",
		AgentSocket: os.Getenv(constants.EnvNameSSHAuthSock),
		PrivateKey:  []byte(privateKey),
		Timeout:     controlPlaneSSHTimeout,
	}
	if privateKey == "" {
		release := progress.FromCtx(ctx).RequestYubiKeyTouch("SSH into control-plane server " + server.Name)
		defer release()
	}

	var problems []error
	if server.PublicIP != "" {
		opts.Hostname = server.PublicIP
		connection, err := openControlPlaneSSH(ctx, opts)
		if err == nil {
			return connection, nil
		}
		problems = append(problems, err)
	}
	if server.PrivateIP != "" && server.Gateway != "" {
		opts.Hostname, opts.Bastion = server.PrivateIP, server.Gateway
		connection, err := openControlPlaneSSH(ctx, opts)
		if err == nil {
			return connection, nil
		}
		problems = append(problems, err)
	}
	if len(problems) == 0 {
		return nil, errors.New("it has no address to reach it on")
	}
	return nil, errors.Join(problems...)
}

// KeepFailoverIPOn makes sure the API's failover IP points to one of these servers' public
// addresses, and otherwise moves it to the first. Without a failover IP it does nothing.
func (h *Hetzner) KeepFailoverIPOn(ctx context.Context, addresses []string) error {
	if !config.ControlPlaneInHetznerBareMetal() || len(addresses) == 0 {
		return nil
	}
	endpoint := config.ParsedGeneralConfig.Cloud.Hetzner.ControlPlane.BareMetal.Endpoint
	if !endpoint.IsFailoverIP {
		return nil
	}

	active, err := h.getActiveServerIP(ctx, endpoint.Host)
	if err != nil {
		return fmt.Errorf("asking which server has the failover IP: %w", err)
	}
	if slices.Contains(addresses, active) {
		return nil
	}
	return h.pointFailoverIPTo(ctx, endpoint.Host, addresses[0])
}
