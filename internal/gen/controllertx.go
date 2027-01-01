package gen

import (
	"strings"

	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/templates"
)

// RenderControllerMethodTx renders a controller method through the explicit
// transaction template with pre-flow / tx-body / post-flow slices (response
// is data []*models.Response, err error — matching the controller interface).
func (s *Service) RenderControllerMethodTx(endpoint, preFlow, txBody, postFlow string) (string, error) {
	return s.render(templates.ControllerMethodTx, templates.ControllerTxMethodData{
		StructName:   common.LowerFirst(s.Mapping.Service) + "Controller",
		Name:         endpoint,
		Receiver:     common.GoCtrlRecv,
		CtxName:      common.GoCtx,
		RequestType:  "models." + s.requestType(endpoint),
		ResponseType: "models." + s.responseType(endpoint),
		PreFlow:      strings.TrimRight(preFlow, "\n"),
		TxBody:       strings.TrimRight(txBody, "\n"),
		PostFlow:     strings.TrimRight(postFlow, "\n"),
	})
}
