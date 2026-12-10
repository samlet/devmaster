package main

import (
	devmaster "github.com/xiaofeiwu/devmaster/backend/client"
)

type devmasterListOptions = devmaster.ListOptions
type devmasterCreateInput = devmaster.CreateInput

func newCreateInput(product, itemType, title, description, priority, assignee, issuer string) devmaster.CreateInput {
	return devmaster.CreateInput{
		ProductID: product, Type: itemType, Title: title, DescriptionMD: description,
		Priority: priority, AssigneeID: assignee, AssigneeIssuer: issuer,
	}
}
